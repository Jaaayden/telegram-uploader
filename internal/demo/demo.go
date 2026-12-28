// Package demo provides an in-memory Telegram transport and sample videos so
// the interface can be exercised without credentials or network access. It
// backs the --demo flag (previews, screenshots) and the --smoke self-test that
// CI runs against the packaged application.
package demo

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Jaaayden/telegram-uploader/internal/credentials"
	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

const (
	mib = int64(1) << 20
	// MaxUploadBytes mirrors the usual Bot limit so the oversize flow shows up.
	MaxUploadBytes = 2000 * mib
	// simulatedRate is the pretend link speed when no limit is configured.
	simulatedRate = 24 * mib
	tick          = 100 * time.Millisecond
)

// Channel is the channel the demo binds to.
var Channel = model.Channel{ID: 1000000001, AccessHash: 1, Title: "演示频道"}

// Client simulates uploads at a steady rate and honours the rate limiter.
type Client struct {
	limiter     *tgtransport.RateLimiter
	binding     chan tgtransport.BindingEvent
	mu          sync.Mutex
	concurrency int
	nextID      int
	nextDocID   int64
}

var _ tgtransport.AlbumGateway = (*Client)(nil)

// NewClient matches the signature the service uses to build its transport.
func NewClient(config tgtransport.Config, _ tgtransport.Events) *Client {
	return &Client{
		limiter:     config.RateLimiter,
		binding:     make(chan tgtransport.BindingEvent, 1),
		concurrency: config.UploadConcurrency,
		nextID:      100,
	}
}

func (c *Client) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (c *Client) WaitReady(ctx context.Context) (tgtransport.Identity, error) {
	select {
	case <-time.After(300 * time.Millisecond):
		return tgtransport.Identity{BotID: 1, Username: "demo_uploader_bot", MaxUploadBytes: MaxUploadBytes, MaxUploadExact: true}, nil
	case <-ctx.Done():
		return tgtransport.Identity{}, ctx.Err()
	}
}

func (c *Client) BeginChannelBinding() (string, error) {
	// A real client waits for the code to appear in the channel; the demo
	// simply confirms after a moment.
	time.AfterFunc(2*time.Second, func() {
		select {
		case c.binding <- tgtransport.BindingEvent{Channel: Channel}:
		default:
		}
	})
	return "TGUP_VERIFY_DEMO0000000000000000", nil
}

func (c *Client) BindingEvents() <-chan tgtransport.BindingEvent { return c.binding }

func (c *Client) ValidateChannel(_ context.Context, channel model.Channel) (model.Channel, error) {
	return channel, nil
}

func (c *Client) SetUploadConcurrency(value int) int {
	c.mu.Lock()
	switch value {
	case tgtransport.UploadConcurrencyAuto, tgtransport.UploadConcurrencyCompatibility, tgtransport.UploadConcurrencyBalanced, tgtransport.UploadConcurrencyFast:
		c.concurrency = value
	default:
		c.concurrency = tgtransport.DefaultUploadConcurrency
	}
	got := c.concurrency
	c.mu.Unlock()
	return got
}

func (c *Client) EffectiveUploadConcurrency() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.concurrency == tgtransport.UploadConcurrencyAuto {
		return tgtransport.DefaultAutoConcurrencyInitial
	}
	return c.concurrency
}

func (c *Client) UploadVideo(ctx context.Context, request tgtransport.UploadRequest, onProgress func(model.Progress)) (int, error) {
	if err := c.simulateTransfer(ctx, request, onProgress); err != nil {
		return 0, err
	}
	if request.BeforeSend != nil {
		if err := request.BeforeSend(); err != nil {
			return 0, err
		}
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	return id, nil
}

func (c *Client) StageVideo(ctx context.Context, request tgtransport.UploadRequest, onProgress func(model.Progress)) (model.StagedMedia, error) {
	if err := c.simulateTransfer(ctx, request, onProgress); err != nil {
		return model.StagedMedia{}, err
	}
	c.mu.Lock()
	c.nextDocID++
	docID := 1000 + c.nextDocID
	c.mu.Unlock()
	kind := model.StagedDocument
	if request.MediaKind == model.MediaImage && request.ImageSendMode != model.ImageSendDocument {
		kind = model.StagedPhoto
	}
	now := time.Now().UTC()
	staged := model.StagedMedia{
		Kind:          kind,
		AccessHash:    1,
		FileReference: []byte("demo-ref"),
		StagedAt:      &now,
	}
	if kind == model.StagedPhoto {
		staged.PhotoID = docID
	} else {
		staged.DocumentID = docID
		staged.PreserveVideo = request.MediaKind != model.MediaImage
	}
	return staged, nil
}

func (c *Client) SendAlbum(ctx context.Context, _ model.Channel, items []tgtransport.AlbumItem) ([]int, error) {
	if len(items) == 0 || len(items) > model.MaxAlbumSize {
		return nil, fmt.Errorf("demo: invalid album size %d", len(items))
	}
	for _, item := range items {
		if item.RandomID == 0 {
			return nil, errors.New("demo: zero random_id")
		}
	}
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.mu.Lock()
	ids := make([]int, len(items))
	for i := range items {
		c.nextID++
		ids[i] = c.nextID
	}
	c.mu.Unlock()
	return ids, nil
}

func (c *Client) simulateTransfer(ctx context.Context, request tgtransport.UploadRequest, onProgress func(model.Progress)) error {
	if request.File == nil {
		return errors.New("demo: missing file")
	}
	info, err := request.File.Stat()
	if err != nil {
		return err
	}
	total := info.Size()
	windowStart := time.Now()
	var done, windowBytes int64
	// Like the real transport, continue a recent partial upload.
	fileID := request.Resume.FileID
	if request.Resume.Usable(total) {
		done = request.Resume.ResumedBytes()
		windowBytes = done
	} else {
		fileID = time.Now().UnixNano()
	}
	rate := float64(simulatedRate)
	step := simulatedRate / int64(time.Second/tick)
	for done < total {
		stepBegan := time.Now()
		chunk := min(step, total-done)
		limit := c.limiter.Limit()
		if limit > 0 {
			// Keep progress smooth under a low limit: ten slices per second.
			chunk = min(chunk, max(limit/10, 1))
		}
		if err := c.limiter.Wait(ctx, int(chunk)); err != nil {
			return err
		}
		if remaining := tick - time.Since(stepBegan); remaining > 0 {
			timer := time.NewTimer(remaining)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
		done += chunk
		if request.OnCheckpoint != nil && total > tgtransport.BigFileThreshold {
			request.OnCheckpoint(tgtransport.ResumeToken{
				FileID: fileID, Parts: int(done / tgtransport.UploadPartSize),
				PartSize: tgtransport.UploadPartSize, Size: total, At: time.Now(),
			})
		}
		if onProgress != nil {
			// Report the recent rate so a changed limit shows up at once.
			now := time.Now()
			if elapsed := now.Sub(windowStart).Seconds(); elapsed >= 1 {
				rate = float64(done-windowBytes) / elapsed
				windowStart, windowBytes = now, done
			}
			onProgress(model.Progress{BytesDone: done, BytesTotal: total, BytesPerSecond: rate, At: now})
		}
	}
	return nil
}

// Secrets keeps credentials in memory so the demo never touches the system
// keychain (which could prompt, or block an unattended CI run).
type Secrets struct {
	mu     sync.Mutex
	values map[string]string
}

// NewSecrets returns a store pre-filled with placeholder credentials.
func NewSecrets() *Secrets {
	return &Secrets{values: map[string]string{"hash": "demo-api-hash", "token": "1:demo-token"}}
}

func (s *Secrets) get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[key]
	if !ok {
		return "", credentials.ErrNotFound
	}
	return value, nil
}

func (s *Secrets) set(key, value string) error {
	s.mu.Lock()
	s.values[key] = value
	s.mu.Unlock()
	return nil
}

func (s *Secrets) GetBotToken() (string, error)      { return s.get("token") }
func (s *Secrets) SetBotToken(v string) error        { return s.set("token", v) }
func (s *Secrets) GetAPIHash() (string, error)       { return s.get("hash") }
func (s *Secrets) SetAPIHash(v string) error         { return s.set("hash", v) }
func (s *Secrets) GetProxyPassword() (string, error) { return s.get("proxy") }
func (s *Secrets) SetProxyPassword(v string) error   { return s.set("proxy", v) }
func (s *Secrets) DeleteProxyPassword() error {
	s.mu.Lock()
	delete(s.values, "proxy")
	s.mu.Unlock()
	return nil
}

// Sample is one generated video.
type Sample struct {
	Name string
	Size int64
}

// QueueSamples are queued at startup; FolderSamples wait in a second folder
// for the "add folder" flow.
var (
	QueueSamples = []Sample{
		{"01 开场与课程介绍.mp4", 186 * mib},
		{"02 环境准备.mp4", 412 * mib},
		{"03 封面海报.jpg", 2 * mib},
		{"04 架构示意图.png", 3 * mib},
		{"05 进阶技巧（下）.mp4", 2360 * mib},
		{"06 常见问题答疑.mp4", 498 * mib},
		{"07 实拍图集.jpg", 4 * mib},
		{"08 总结与后续.mp4", 143 * mib},
	}
	FolderSamples = []Sample{
		{"番外 1 花絮.mp4", 88 * mib},
		{"番外 2 海报原图.png", 6 * mib},
		{"番外 3 剧照.jpg", 3 * mib},
	}
)

// WriteSamples creates sparse MP4 files or real sample PNG/JPEG images in dir.
// They take minimal disk space and let demo mode preview thumbnails too.
func WriteSamples(dir string, samples []Sample) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for idx, sample := range samples {
		path := filepath.Join(dir, sample.Name)
		ext := strings.ToLower(filepath.Ext(sample.Name))
		if ext == ".jpg" || ext == ".jpeg" || ext == ".png" {
			if err := writeDemoImage(path, ext, idx); err != nil {
				return fmt.Errorf("demo: write %s: %w", sample.Name, err)
			}
			continue
		}
		if err := writeSparseMP4(path, sample.Size); err != nil {
			return fmt.Errorf("demo: write %s: %w", sample.Name, err)
		}
	}
	return nil
}

func writeDemoImage(path, ext string, seed int) error {
	w, h := 320, 200
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := uint8((x*255/w + seed*47) % 256)
			g := uint8((y*255/h + seed*73) % 256)
			b := uint8((180 + seed*29) % 256)
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var encErr error
	if ext == ".png" {
		encErr = png.Encode(out, img)
	} else {
		encErr = jpeg.Encode(out, img, &jpeg.Options{Quality: 85})
	}
	closeErr := out.Close()
	if encErr != nil {
		return encErr
	}
	return closeErr
}

func writeSparseMP4(path string, size int64) error {
	file := mp4.NewFile()
	ftyp := mp4.CreateFtyp()
	moov := mp4.NewMoovBox()
	mvhd := mp4.CreateMvhd()
	mvhd.Timescale = 1000
	mvhd.Duration = 600_000
	moov.AddChild(mvhd)
	track := mp4.CreateEmptyTrak(1, 1000, "video", "und")
	track.Mdia.Mdhd.Duration = 600_000
	stbl := track.Mdia.Minf.Stbl
	stbl.Stts.SampleCount = []uint32{1}
	stbl.Stts.SampleTimeDelta = []uint32{600_000}
	if err := stbl.Stsc.AddEntry(1, 1, 1); err != nil {
		return err
	}
	stbl.Stsz.SampleUniformSize = 4
	stbl.Stsz.SampleNumber = 1
	stbl.Stco.ChunkOffset = []uint32{0}
	track.Tkhd.Width = mp4.Fixed32(1920 << 16)
	track.Tkhd.Height = mp4.Fixed32(1080 << 16)
	moov.AddChild(track)
	mdat := &mp4.MdatBox{Data: []byte{0, 1, 2, 3}}
	file.AddChild(ftyp, 0)
	mdatStart := ftyp.Size() + moov.Size()
	stbl.Stco.ChunkOffset = []uint32{uint32(mdatStart + mdat.HeaderSize())}
	file.AddChild(moov, ftyp.Size())
	file.AddChild(mdat, mdatStart)

	var encoded bytes.Buffer
	if err := file.Encode(&encoded); err != nil {
		return err
	}
	data := encoded.Bytes()
	if size < int64(len(data)) {
		size = int64(len(data))
	}
	// Stretch the trailing mdat box to the requested size, then let the file
	// system provide the (sparse) payload.
	binary.BigEndian.PutUint32(data[mdatStart:], uint32(size-int64(mdatStart)))
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := out.Write(data); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Truncate(size); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
