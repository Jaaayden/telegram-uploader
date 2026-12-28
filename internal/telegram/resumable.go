package telegram

import (
	"context"
	"crypto/md5" // #nosec G501 -- required by Telegram inputFile protocol for <=10 MiB uploads
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	// UploadPartSize is the size of every part but the last.
	UploadPartSize = uploadPartSize
	// BigFileThreshold is where Telegram switches from upload.saveFilePart to
	// upload.saveBigFilePart (10 MiB). Only big files can be resumed.
	BigFileThreshold = bigFileThreshold
	// bigFileThreshold is the unexported alias kept for package-internal use.
	bigFileThreshold = 10 << 20
	// maxPartFalseRetries caps consecutive false acknowledgements from
	// upload.saveFilePart / upload.saveBigFilePart so a persistently rejected
	// part cannot loop forever.
	maxPartFalseRetries = 5
)

// ResumeToken identifies a partially uploaded big file on Telegram's side:
// the file ID chosen for it and how many leading parts were confirmed. The
// zero value means "start a new upload".
//
// A token is always worth trying, however old it is. Telegram only keeps
// parts for a limited, undocumented time, but it reports missing ones when
// the message is submitted, and they can then be sent again under the same
// file ID. Trying therefore never transfers more than starting over would.
type ResumeToken struct {
	FileID int64
	// Parts is the number of parts confirmed without a gap from the start.
	Parts int
	// PartSize and Size guard against resuming with a different layout.
	PartSize int
	Size     int64
	// At is when the newest part was confirmed (informational).
	At time.Time
}

// Usable reports whether the token can continue an upload of a file of size
// bytes with this client's part size.
func (t ResumeToken) Usable(size int64) bool {
	return t.usable(size, uploadPartSize)
}

// ResumedBytes is how much of the file the token already covers.
func (t ResumeToken) ResumedBytes() int64 {
	return min(int64(t.Parts)*int64(t.PartSize), t.Size)
}

func (t ResumeToken) usable(size int64, partSize int) bool {
	return t.FileID != 0 && t.Parts > 0 && t.PartSize == partSize && t.Size == size &&
		int64(t.Parts)*int64(partSize) < size+int64(partSize)
}

// partSaver covers the two Telegram part-upload RPCs.
type partSaver interface {
	UploadSaveFilePart(ctx context.Context, request *tg.UploadSaveFilePartRequest) (bool, error)
	UploadSaveBigFilePart(ctx context.Context, request *tg.UploadSaveBigFilePartRequest) (bool, error)
}

// resumableUpload transfers a file part by part in parallel using a
// caller-supplied file ID. Files > 10 MiB use upload.saveBigFilePart and
// support resuming; files <= 10 MiB use upload.saveFilePart with an MD5
// checksum so they bypass gotd's single-threaded small-file loop.
type resumableUpload struct {
	api      partSaver
	file     io.ReaderAt
	name     string
	size     int64
	partSize int
	threads  int
	small    bool
	slots    *concurrencyController
	limiter  *RateLimiter
	// progress receives the confirmed byte count (it may arrive out of order).
	progress func(ctx context.Context, state uploader.ProgressState) error
	// checkpoint receives every advance of the gap-free prefix (big files only).
	checkpoint  func(ResumeToken)
	onFloodWait func(time.Duration)
	now         func() time.Time
}

func computeFileMD5(ctx context.Context, r io.ReaderAt, size int64) (string, error) {
	hasher := md5.New() // #nosec G401 -- required by Telegram inputFile protocol
	reader := io.NewSectionReader(r, 0, size)
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := reader.Read(buf)
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func newFileID() (int64, error) {
	var raw [8]byte
	for {
		if _, err := rand.Read(raw[:]); err != nil {
			return 0, err
		}
		if id := int64(binary.LittleEndian.Uint64(raw[:])); id != 0 {
			return id, nil
		}
	}
}

func (u *resumableUpload) totalParts() int {
	return int((u.size + int64(u.partSize) - 1) / int64(u.partSize))
}

// run uploads every part that token does not already cover and returns the
// input file for messages.sendMedia together with the file ID it used.
func (u *resumableUpload) run(ctx context.Context, token ResumeToken) (tg.InputFileClass, int64, error) {
	if u.size <= 0 {
		return nil, 0, errors.New("文件为空")
	}
	if u.now == nil {
		u.now = time.Now
	}
	totalParts := u.totalParts()
	if u.small {
		md5Hex, err := computeFileMD5(ctx, u.file, u.size)
		if err != nil {
			return nil, 0, fmt.Errorf("计算文件校验和失败：%w", err)
		}
		fileID, err := newFileID()
		if err != nil {
			return nil, 0, fmt.Errorf("生成文件标识失败：%w", err)
		}
		var (
			mu        sync.Mutex
			confirmed int64
		)
		err = u.transfer(ctx, fileID, 0, totalParts, func(ctx context.Context, _, length int) error {
			mu.Lock()
			confirmed += int64(length)
			uploaded := confirmed
			mu.Unlock()
			if u.progress != nil {
				return u.progress(ctx, uploader.ProgressState{Uploaded: uploaded, Total: u.size})
			}
			return nil
		})
		if err != nil {
			return nil, fileID, err
		}
		return &tg.InputFile{ID: fileID, Parts: totalParts, Name: u.name, MD5Checksum: md5Hex}, fileID, nil
	}

	fileID, firstPart := token.FileID, token.Parts
	if !token.usable(u.size, u.partSize) {
		id, err := newFileID()
		if err != nil {
			return nil, 0, fmt.Errorf("生成文件标识失败：%w", err)
		}
		fileID, firstPart = id, 0
	}
	firstPart = min(firstPart, totalParts)

	var (
		mu        sync.Mutex
		done      = make([]bool, totalParts)
		prefix    = firstPart
		confirmed = min(int64(firstPart)*int64(u.partSize), u.size)
		// reportMu orders checkpoint callbacks; reported is the newest one.
		reportMu sync.Mutex
		reported = firstPart
	)
	if u.progress != nil && confirmed > 0 {
		// Show the resumed position at once instead of starting from zero.
		_ = u.progress(ctx, uploader.ProgressState{Uploaded: confirmed, Total: u.size})
	}
	err := u.transfer(ctx, fileID, firstPart, totalParts, func(ctx context.Context, part, length int) error {
		mu.Lock()
		done[part] = true
		confirmed += int64(length)
		uploaded := confirmed
		advanced := false
		for prefix < totalParts && done[prefix] {
			prefix++
			advanced = true
		}
		resume := ResumeToken{FileID: fileID, Parts: prefix, PartSize: u.partSize, Size: u.size, At: u.now()}
		mu.Unlock()
		if advanced && u.checkpoint != nil {
			// Workers reach this point in any order. Report under a lock and
			// skip anything older than what was already reported, so the
			// caller only ever sees the checkpoint move forward.
			reportMu.Lock()
			if resume.Parts > reported {
				reported = resume.Parts
				u.checkpoint(resume)
			}
			reportMu.Unlock()
		}
		if u.progress != nil {
			return u.progress(ctx, uploader.ProgressState{Uploaded: uploaded, Total: u.size})
		}
		return nil
	})
	if err != nil {
		return nil, fileID, err
	}
	return &tg.InputFileBig{ID: fileID, Parts: totalParts, Name: u.name}, fileID, nil
}

// repair sends parts [0, parts) again under the same file ID. It is used when
// Telegram reports at submission that parts of a resumed upload are gone:
// those can only be the ones from the earlier session. report receives the
// repaired byte count and may be called concurrently.
func (u *resumableUpload) repair(ctx context.Context, fileID int64, parts int, report func(done, total int64)) error {
	parts = min(parts, u.totalParts())
	total := min(int64(parts)*int64(u.partSize), u.size)
	var mu sync.Mutex
	var done int64
	return u.transfer(ctx, fileID, 0, parts, func(_ context.Context, _, length int) error {
		mu.Lock()
		done += int64(length)
		current := done
		mu.Unlock()
		if report != nil {
			report(current, total)
		}
		return nil
	})
}

// transfer uploads parts [from, to) with the configured concurrency (or shared
// adaptive slot pool) and rate limit. confirmed runs on a worker after each
// part is stored and its slot/buffer are released.
func (u *resumableUpload) transfer(ctx context.Context, fileID int64, from, to int, confirmed func(ctx context.Context, part, length int) error) error {
	if to <= from {
		return ctx.Err()
	}
	totalParts := u.totalParts()
	partBytes := func(part int) int64 {
		if part == totalParts-1 {
			return u.size - int64(part)*int64(u.partSize)
		}
		return int64(u.partSize)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	parts := make(chan int)
	var (
		wg       sync.WaitGroup
		failOnce sync.Once
		failure  error
	)
	fail := func(err error) {
		failOnce.Do(func() {
			failure = err
			cancel()
		})
	}
	maxWorkers := max(u.threads, 1)
	if u.slots != nil {
		maxWorkers = max(u.slots.MaxWorkers(), 1)
	}
	workers := min(to-from, maxWorkers)
	// Acquire the concurrency slot before pacing and borrowing buffers so rate
	// limiting scales smoothly with active slots and memory stays bounded.
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for part := range parts {
				length := int(partBytes(part))
				saveErr := u.uploadPart(ctx, fileID, part, totalParts, length)
				if saveErr != nil {
					fail(saveErr)
					return
				}
				if err := confirmed(ctx, part, length); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
feed:
	for part := from; part < to; part++ {
		select {
		case parts <- part:
		case <-ctx.Done():
			break feed
		}
	}
	close(parts)
	wg.Wait()
	if failure != nil {
		return failure
	}
	return ctx.Err()
}

func (u *resumableUpload) uploadPart(ctx context.Context, fileID int64, part, totalParts, length int) error {
	rejects := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var release func()
		if u.slots != nil {
			var err error
			release, err = u.slots.Acquire(ctx)
			if err != nil {
				return err
			}
		}
		if err := u.pace(ctx, length); err != nil {
			if release != nil {
				release()
			}
			return err
		}
		buffer, putBuf := borrowPartBuffer(u.partSize)
		n, readErr := u.file.ReadAt(buffer[:length], int64(part)*int64(u.partSize))
		if n != length || (readErr != nil && !(errors.Is(readErr, io.EOF) && part == totalParts-1)) {
			putBuf()
			if release != nil {
				release()
			}
			if readErr == nil {
				readErr = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("读取文件失败：%w", readErr)
		}
		saved, rtt, saveErr := u.savePartOnce(ctx, fileID, part, totalParts, buffer[:length])
		putBuf()
		if release != nil {
			release()
		}
		if saveErr != nil {
			if d, ok := tgerr.AsFloodWait(saveErr); ok {
				wait := d + time.Second
				if u.slots != nil {
					u.slots.RecordBackoff("flood_wait")
				}
				if u.onFloodWait != nil {
					u.onFloodWait(wait)
				}
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
					continue
				case <-ctx.Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return ctx.Err()
				}
			}
			if ctx.Err() == nil && u.slots != nil {
				u.slots.RecordBackoff("part_error")
			}
			return fmt.Errorf("上传分片 %d 失败：%w", part, saveErr)
		}
		if saved {
			if u.slots != nil {
				u.slots.RecordPart(length, rtt)
			}
			return nil
		}
		rejects++
		if rejects >= maxPartFalseRetries {
			if u.slots != nil {
				u.slots.RecordBackoff("part_error")
			}
			return fmt.Errorf("上传分片 %d 失败：Telegram 多次拒绝保存分片", part)
		}
	}
}

// pace spends the rate-limit allowance in small slices so several workers
// share it smoothly.
func (u *resumableUpload) pace(ctx context.Context, length int) error {
	for length > 0 {
		chunk := min(length, rateLimitChunk)
		if err := u.limiter.Wait(ctx, chunk); err != nil {
			return err
		}
		length -= chunk
	}
	return nil
}

func (u *resumableUpload) savePartOnce(ctx context.Context, fileID int64, part, totalParts int, data []byte) (bool, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	start := time.Now()
	var (
		saved bool
		err   error
	)
	if u.small {
		saved, err = u.api.UploadSaveFilePart(ctx, &tg.UploadSaveFilePartRequest{
			FileID:   fileID,
			FilePart: part,
			Bytes:    data,
		})
	} else {
		saved, err = u.api.UploadSaveBigFilePart(ctx, &tg.UploadSaveBigFilePartRequest{
			FileID:         fileID,
			FilePart:       part,
			FileTotalParts: totalParts,
			Bytes:          data,
		})
	}
	return saved, time.Since(start), err
}

// isMissingPartsError reports whether Telegram rejected the final request
// because uploaded parts are gone or inconsistent. That rejection happens
// before any message is created, so re-uploading cannot duplicate a post.
func isMissingPartsError(err error) bool {
	rpcErr, ok := tgerr.As(err)
	if !ok {
		return false
	}
	return strings.HasPrefix(rpcErr.Type, "FILE_PART") || strings.HasPrefix(rpcErr.Message, "FILE_PART")
}
