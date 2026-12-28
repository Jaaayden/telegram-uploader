package telegram

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/telegram/message/unpack"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/Jaaayden/telegram-uploader/internal/diagnostics"
	"github.com/Jaaayden/telegram-uploader/internal/media"
	"github.com/Jaaayden/telegram-uploader/internal/model"
)

const (
	// Telegram recommends 512 KiB parts to reduce protocol overhead. This is
	// also the protocol maximum, so throughput profiles vary concurrency rather
	// than attempting to increase the part size.
	uploadPartSize                    = uploader.MaximumPartSize
	uploadConnectionPoolMaximum int64 = AutoConcurrencyMax
	progressUpdateInterval            = 100 * time.Millisecond
	// speedWindow is how far back the displayed transfer rate looks. A longer
	// window is smoother; a lifetime average would hide slowdowns and speedups.
	speedWindow = 5 * time.Second
)

var (
	_ ConcurrentStageGateway = (*Client)(nil)
	_ PreuploadGateway       = (*Client)(nil)
)

type speedSample struct {
	at    time.Time
	bytes int64
}

type uploadProgressReporter struct {
	mu         sync.Mutex
	started    time.Time
	lastUpdate time.Time
	lastBytes  int64
	interval   time.Duration
	callback   func(model.Progress)
	pending    model.Progress
	hasPending bool
	closed     bool
	wake       chan struct{}
	stop       chan struct{}
	done       chan struct{}
	closeOnce  sync.Once
	now        func() time.Time
	samples    []speedSample
}

func newUploadProgressReporter(callback func(model.Progress)) *uploadProgressReporter {
	p := &uploadProgressReporter{
		now:      time.Now,
		started:  time.Now(),
		interval: progressUpdateInterval,
		callback: callback,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go p.dispatch()
	return p
}

// startAt tells the reporter that an upload resumes with bytes already on the
// server, so they are not counted as transferred during this attempt.
func (p *uploadProgressReporter) startAt(bytes int64) {
	p.mu.Lock()
	p.lastBytes = bytes
	p.samples = append(p.samples[:0], speedSample{at: p.started, bytes: bytes})
	p.mu.Unlock()
}

func (p *uploadProgressReporter) Chunk(ctx context.Context, state uploader.ProgressState) error {
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if state.Uploaded < p.lastBytes {
		p.mu.Unlock()
		return nil
	}
	p.lastBytes = state.Uploaded
	now := p.now()
	complete := state.Total > 0 && state.Uploaded >= state.Total
	if !complete && !p.lastUpdate.IsZero() && now.Sub(p.lastUpdate) < p.interval {
		p.mu.Unlock()
		return nil
	}
	p.lastUpdate = now
	if p.callback == nil {
		p.mu.Unlock()
		return nil
	}
	speed := p.recordSample(now, state.Uploaded)
	p.pending = model.Progress{
		BytesDone:      state.Uploaded,
		BytesTotal:     state.Total,
		BytesPerSecond: speed,
		At:             now,
	}
	p.hasPending = true
	p.mu.Unlock()

	// gotd invokes Chunk synchronously from every upload worker. Only signal a
	// single-slot dispatcher here; rendering and durable queue writes must never
	// consume a network worker or make other workers wait behind a callback.
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

// recordSample adds a point and returns the rate over the last speedWindow.
// With a single sample it falls back to the average since the upload started.
// The caller must hold p.mu.
func (p *uploadProgressReporter) recordSample(at time.Time, uploaded int64) float64 {
	p.samples = append(p.samples, speedSample{at: at, bytes: uploaded})
	cutoff := at.Add(-speedWindow)
	for len(p.samples) > 2 && p.samples[1].at.Before(cutoff) {
		p.samples = p.samples[1:]
	}
	base := speedSample{at: p.started}
	if len(p.samples) > 1 {
		base = p.samples[0]
	}
	elapsed := at.Sub(base.at).Seconds()
	if elapsed <= 0 {
		return 0
	}
	return float64(uploaded-base.bytes) / elapsed
}

func (p *uploadProgressReporter) dispatch() {
	defer close(p.done)
	for {
		select {
		case <-p.wake:
			p.deliverLatest()
		case <-p.stop:
			p.deliverLatest()
			return
		}
	}
}

func (p *uploadProgressReporter) deliverLatest() {
	for {
		p.mu.Lock()
		if !p.hasPending {
			p.mu.Unlock()
			return
		}
		progress := p.pending
		p.hasPending = false
		callback := p.callback
		p.mu.Unlock()
		if callback != nil {
			callback(progress)
		}
	}
}

// Close flushes the latest coalesced progress and waits until no callback can
// outlive UploadVideo. In the successful path this is the boundary that makes
// the durable JobSending transition complete before messages.sendMedia.
func (p *uploadProgressReporter) Close() {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		close(p.stop)
	})
	<-p.done
}

func newUploadEngine(api uploader.Client, progress uploader.Progress, threads int) *uploader.Uploader {
	threads = normalizeUploadConcurrency(threads)
	if threads == UploadConcurrencyAuto {
		threads = DefaultAutoConcurrencyInitial
	}
	return uploader.NewUploader(api).
		WithPartSize(uploadPartSize).
		WithThreads(threads).
		WithProgress(progress)
}

func (c *Client) UploadVideo(ctx context.Context, request UploadRequest, onProgress func(model.Progress)) (int, error) {
	var messageID int
	err := c.withUploadedVideo(ctx, request, onProgress, func(file *uploadedVideo) error {
		var err error
		messageID, err = c.commitUploadedVideo(file)
		return err
	})
	if err != nil {
		return 0, err
	}
	return messageID, nil
}

// PreuploadVideo validates the target channel and transfers all file parts to
// Telegram without calling BeforeSend or messages.sendMedia. The returned
// PreparedUpload can later be submitted in queue order with CommitPreparedVideo.
func (c *Client) PreuploadVideo(ctx context.Context, request UploadRequest, onProgress func(model.Progress)) (*PreparedUpload, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if request.RandomID == 0 {
		return nil, errors.New("random_id 不能为空")
	}
	requestCtx, release, err := c.beginRequest(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	uploadAPI, err := c.connectedUploadAPI()
	if err != nil {
		return nil, err
	}
	if _, err := c.validateChannelCached(requestCtx, request.Channel); err != nil {
		return nil, err
	}
	return c.transferVideoParts(requestCtx, uploadAPI, request, onProgress)
}

// CommitPreparedVideo submits a previously pre-uploaded video as a channel
// message after running BeforeSend and waiting for the channel send slot.
func (c *Client) CommitPreparedVideo(ctx context.Context, prepared *PreparedUpload, request UploadRequest) (int, error) {
	if prepared == nil || prepared.inputFile == nil {
		return 0, fmt.Errorf("%w：预上传结果无效", ErrUploadData)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if request.RandomID == 0 {
		return 0, errors.New("random_id 不能为空")
	}
	requestCtx, release, err := c.beginRequest(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	api, err := c.connectedAPI()
	if err != nil {
		return 0, err
	}
	validatedChannel, err := c.validateChannelCached(requestCtx, request.Channel)
	if err != nil {
		return 0, err
	}
	request.Channel = validatedChannel
	request = prepareUploadRequest(request)
	if request.OnCheckpoint == nil {
		request.OnCheckpoint = prepared.onCheckpoint
	}
	var repair func() error
	if prepared.repair != nil && prepared.resumedParts > 0 {
		repair = func() error {
			return prepared.repair(requestCtx, prepared.path, request.File, request.OnRepair)
		}
	}
	buildMedia := func() message.MediaOption {
		return buildUploadedMedia(prepared.inputFile, request)
	}
	return c.commitUploadedVideo(&uploadedVideo{
		ctx:        requestCtx,
		api:        api,
		engine:     newUploadEngine(api, nil, c.currentUploadConcurrency()),
		request:    request,
		buildMedia: buildMedia,
		repair:     repair,
	})
}

func (c *Client) commitUploadedVideo(file *uploadedVideo) (int, error) {
	if file.request.BeforeSend != nil {
		if err := file.request.BeforeSend(); err != nil {
			return 0, err
		}
	}
	// Cancellation can race with a durable BeforeSend callback. Re-check at
	// the exact submission boundary so a completed local fsync never causes
	// a deliberately cancelled job to enter messages.sendMedia.
	if err := file.ctx.Err(); err != nil {
		return 0, err
	}
	submit := func() (tg.UpdatesClass, error) {
		return message.NewSender(file.api).
			WithUploader(file.engine).
			To(file.peer()).
			RandomID(file.request.RandomID).
			Media(file.ctx, file.buildMedia())
	}
	updatesResult, err := submitUploaded(c, file, true, submit)
	if err != nil {
		var submitted *submitError
		if !errors.As(err, &submitted) {
			return 0, err
		}
		if rpcErr, ok := tgerr.As(submitted.err); ok && rpcErr.IsCodeOneOf(400, 403) {
			return 0, fmt.Errorf("%w：%w", ErrSendRejected, submitted.err)
		}
		return 0, fmt.Errorf("%w：提交频道消息失败：%w", ErrSendOutcomeUnknown, submitted.err)
	}
	id, err := unpack.MessageID(updatesResult, nil)
	if err != nil {
		return 0, fmt.Errorf("%w：消息已发送但无法读取消息 ID：%w", ErrSendOutcomeUnknown, err)
	}
	return id, nil
}

// StageVideo uploads a video and attaches it to the channel with
// messages.uploadMedia, without posting it. The result goes into SendAlbum
// later. No channel message exists until then, so every failure here is
// safe to retry.
func (c *Client) StageVideo(ctx context.Context, request UploadRequest, onProgress func(model.Progress)) (model.StagedMedia, error) {
	var staged model.StagedMedia
	err := c.withUploadedVideo(ctx, request, onProgress, func(file *uploadedVideo) error {
		submit := func() (tg.MessageMediaClass, error) {
			return message.NewSender(file.api).
				WithUploader(file.engine).
				To(file.peer()).
				UploadMedia(file.ctx, file.buildMedia())
		}
		// messages.uploadMedia never posts a channel message; do not serialize
		// it behind the 1-second channel send-slot throttle.
		result, err := submitUploaded(c, file, false, submit)
		if err != nil {
			var submitted *submitError
			if !errors.As(err, &submitted) {
				return err
			}
			if ctxErr := file.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if rpcErr, ok := tgerr.As(submitted.err); ok && rpcErr.IsCodeOneOf(400, 403) {
				return fmt.Errorf("%w：%w", ErrSendRejected, submitted.err)
			}
			// messages.uploadMedia never creates a message: retrying is safe.
			return fmt.Errorf("%w：Telegram 未能保存上传的文件：%w", ErrUploadData, submitted.err)
		}
		staged, err = stagedFromMedia(result)
		if err != nil {
			return fmt.Errorf("%w：%w", ErrUploadData, err)
		}
		return nil
	})
	if err != nil {
		return model.StagedMedia{}, err
	}
	return staged, nil
}

func stagedFromMedia(media tg.MessageMediaClass) (model.StagedMedia, error) {
	switch value := media.(type) {
	case *tg.MessageMediaDocument:
		document, ok := value.Document.(*tg.Document)
		if !ok {
			return model.StagedMedia{}, errors.New("Telegram 没有返回上传后的文件")
		}
		for _, attr := range document.Attributes {
			if _, isAnimated := attr.(*tg.DocumentAttributeAnimated); isAnimated {
				_ = diagnostics.Logf("staged_media_animated document_id=%d mime=%q size=%d", document.ID, document.MimeType, document.Size)
				break
			}
		}
		stagedAt := time.Now().UTC()
		return model.StagedMedia{
			Kind:          model.StagedDocument,
			DocumentID:    document.ID,
			AccessHash:    document.AccessHash,
			FileReference: append([]byte(nil), document.FileReference...),
			StagedAt:      &stagedAt,
			PreserveVideo: true,
		}, nil
	case *tg.MessageMediaPhoto:
		photo, ok := value.Photo.(*tg.Photo)
		if !ok {
			return model.StagedMedia{}, errors.New("Telegram 没有返回上传后的图片")
		}
		stagedAt := time.Now().UTC()
		return model.StagedMedia{
			Kind:          model.StagedPhoto,
			PhotoID:       photo.ID,
			AccessHash:    photo.AccessHash,
			FileReference: append([]byte(nil), photo.FileReference...),
			StagedAt:      &stagedAt,
		}, nil
	default:
		return model.StagedMedia{}, fmt.Errorf("Telegram 返回了意外的媒体类型 %T", media)
	}
}

// submitError is an error returned by the final Telegram request itself
// rather than by the preparation around it.
type submitError struct{ err error }

func (e *submitError) Error() string { return e.err.Error() }
func (e *submitError) Unwrap() error { return e.err }

// uploadedVideo is a video whose parts Telegram has confirmed. The final
// request (sendMedia or uploadMedia) is up to the caller.
type uploadedVideo struct {
	ctx        context.Context
	api        *tg.Client
	engine     *uploader.Uploader
	request    UploadRequest
	buildMedia func() message.MediaOption
	// repair sends parts of an earlier session again under the same file ID;
	// nil when this attempt did not continue an earlier one.
	repair func() error
}

func (v *uploadedVideo) peer() tg.InputPeerClass {
	return &tg.InputPeerChannel{ChannelID: v.request.Channel.ID, AccessHash: v.request.Channel.AccessHash}
}

// submit runs the final request. When throttleSend is true, it waits for the
// channel send slot (1s pacing for messages.sendMedia / sendMultiMedia). When
// Telegram answers that parts of an earlier session are missing (which means
// nothing was created), it sends them again under the same file ID and tries
// once more. An error that remains after that and is not about missing parts
// comes from the request itself; the caller decides what it means.
func submitUploaded[T any](c *Client, v *uploadedVideo, throttleSend bool, request func() (T, error)) (T, error) {
	var zero T
	if throttleSend {
		if err := c.reserveSendSlot(v.ctx); err != nil {
			return zero, err
		}
	}
	result, err := request()
	if isMissingPartsError(err) && v.repair != nil {
		if repairErr := v.repair(); repairErr != nil {
			if ctxErr := v.ctx.Err(); ctxErr != nil {
				// Stopped while restoring parts; no submission is in flight.
				return zero, ctxErr
			}
			return zero, fmt.Errorf("%w：补传被 Telegram 清理的分片失败：%w", ErrUploadData, repairErr)
		}
		if throttleSend {
			if err := c.reserveSendSlot(v.ctx); err != nil {
				return zero, err
			}
		}
		result, err = request()
	}
	if isMissingPartsError(err) {
		// Still missing (or nothing to repair with): nothing was created.
		// Forget the checkpoint so the retry uploads the whole file afresh.
		if v.request.OnCheckpoint != nil {
			v.request.OnCheckpoint(ResumeToken{})
		}
		return zero, fmt.Errorf("%w：Telegram 已清理之前上传的分片，需要重新上传：%w", ErrUploadData, err)
	}
	if err != nil {
		if isChannelInvalidationError(err) {
			c.invalidateChannelCache(v.request.Channel.ID)
		}
		return zero, &submitError{err: err}
	}
	return result, nil
}

// withUploadedVideo validates the request, transfers the file parts and hands
// the confirmed upload to finish, all inside one admitted request.
func (c *Client) withUploadedVideo(ctx context.Context, request UploadRequest, onProgress func(model.Progress), finish func(*uploadedVideo) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if request.RandomID == 0 {
		return errors.New("random_id 不能为空")
	}
	requestCtx, release, err := c.beginRequest(ctx)
	if err != nil {
		return err
	}
	defer release()
	api, err := c.connectedAPI()
	if err != nil {
		return err
	}
	uploadAPI, err := c.connectedUploadAPI()
	if err != nil {
		return err
	}
	validatedChannel, err := c.validateChannelCached(requestCtx, request.Channel)
	if err != nil {
		return err
	}
	request.Channel = validatedChannel
	request = prepareUploadRequest(request)

	prepared, err := c.transferVideoParts(requestCtx, uploadAPI, request, onProgress)
	if err != nil {
		return err
	}

	var repair func() error
	if prepared.repair != nil && prepared.resumedParts > 0 {
		repair = func() error {
			return prepared.repair(requestCtx, prepared.path, request.File, request.OnRepair)
		}
	}
	buildMedia := func() message.MediaOption {
		return buildUploadedMedia(prepared.inputFile, request)
	}
	return finish(&uploadedVideo{
		ctx:        requestCtx,
		api:        api,
		engine:     newUploadEngine(uploadAPI, nil, c.currentUploadConcurrency()),
		request:    request,
		buildMedia: buildMedia,
		repair:     repair,
	})
}

func (c *Client) transferVideoParts(requestCtx context.Context, uploadAPI *tg.Client, request UploadRequest, onProgress func(model.Progress)) (*PreparedUpload, error) {
	file := request.File
	if file == nil {
		opened, err := os.Open(filepath.Clean(request.Path))
		if err != nil {
			return nil, fmt.Errorf("打开文件失败：%w", err)
		}
		defer opened.Close()
		file = opened
	}
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("读取文件失败：%w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("文件路径不是普通文件")
	}
	if info.Size() <= 0 {
		return nil, fmt.Errorf("%w：文件为空", ErrUploadData)
	}
	if request.MediaKind == model.MediaImage && request.ImageSendMode != model.ImageSendDocument && info.Size() > media.TelegramPhotoMaxBytes {
		return nil, fmt.Errorf("相册图片大小 %d 字节超过 Telegram 10 MB 上限，请改用原图文件或自动压缩转换", info.Size())
	}
	c.mu.RLock()
	maxUploadBytes := c.identity.MaxUploadBytes
	c.mu.RUnlock()
	if maxUploadBytes > 0 && info.Size() > maxUploadBytes {
		return nil, fmt.Errorf("文件大小 %d 字节超过当前 Bot 上传上限 %d 字节", info.Size(), maxUploadBytes)
	}
	request = prepareUploadRequest(request)
	isSmall := info.Size() <= bigFileThreshold

	progress := newUploadProgressReporter(onProgress)
	resumedParts := 0
	var resume ResumeToken
	if !isSmall && request.Resume.usable(info.Size(), uploadPartSize) {
		resume = request.Resume
		resumedParts = request.Resume.Parts
		progress.startAt(request.Resume.ResumedBytes())
	}
	var checkpoint func(ResumeToken)
	if !isSmall {
		checkpoint = request.OnCheckpoint
	}
	up := &resumableUpload{
		api:         uploadAPI,
		file:        file,
		name:        request.Name,
		size:        info.Size(),
		partSize:    uploadPartSize,
		threads:     c.concurrency.MaxWorkers(),
		small:       isSmall,
		slots:       c.concurrency,
		limiter:     c.cfg.RateLimiter,
		progress:    progress.Chunk,
		checkpoint:  checkpoint,
		onFloodWait: c.events.OnFloodWait,
	}
	inputFile, fileID, err := up.run(requestCtx, resume)
	progress.Close()
	if err != nil {
		return nil, fmt.Errorf("%w：上传文件数据失败：%w", ErrUploadData, err)
	}
	if err := requestCtx.Err(); err != nil {
		return nil, err
	}

	prepared := &PreparedUpload{
		inputFile:    inputFile,
		fileID:       fileID,
		size:         info.Size(),
		name:         request.Name,
		path:         request.Path,
		resumedParts: resumedParts,
		onCheckpoint: checkpoint,
	}
	if resumedParts > 0 {
		slots := c.concurrency
		limiter := c.cfg.RateLimiter
		fileSize := info.Size()
		fileName := request.Name
		prepared.repair = func(ctx context.Context, filePath string, openFile *os.File, onRepair func(int64, int64)) error {
			readerFile := openFile
			if readerFile == nil {
				opened, openErr := os.Open(filepath.Clean(filePath))
				if openErr != nil {
					return fmt.Errorf("打开文件失败：%w", openErr)
				}
				defer opened.Close()
				readerFile = opened
			}
			repairUpload := &resumableUpload{
				api:         uploadAPI,
				file:        readerFile,
				name:        fileName,
				size:        fileSize,
				partSize:    uploadPartSize,
				threads:     slots.MaxWorkers(),
				slots:       slots,
				limiter:     limiter,
				onFloodWait: c.events.OnFloodWait,
			}
			return repairUpload.repair(ctx, fileID, resumedParts, onRepair)
		}
	}
	return prepared, nil
}

func buildUploadedMedia(inputFile tg.InputFileClass, request UploadRequest) message.MediaOption {
	if request.MediaKind == model.MediaImage {
		if request.ImageSendMode == model.ImageSendDocument {
			mime := request.ImageMetadata.MIME
			if mime == "" {
				mime = media.ImageMIME(request.ImageMetadata.Format)
			}
			if mime == "application/octet-stream" {
				mime = media.ImageMIME(filepath.Ext(request.Name))
			}
			doc := message.UploadedDocument(inputFile, styling.Plain(request.Caption)).
				Filename(request.Name).
				MIME(mime).
				ForceFile(true)
			if request.ImageMetadata.Width > 0 && request.ImageMetadata.Height > 0 {
				doc = doc.Attributes(&tg.DocumentAttributeImageSize{
					W: request.ImageMetadata.Width,
					H: request.ImageMetadata.Height,
				})
			}
			return doc
		}
		return message.UploadedPhoto(inputFile, styling.Plain(request.Caption))
	}

	// Match TDLib (VideosManager.cpp) and Telegram Desktop (api_media.cpp):
	// setting NosoundVideo(true) keeps Telegram from converting short silent
	// MP4 clips into animated GIF documents during messages.uploadMedia, which
	// would subsequently fail messages.sendMultiMedia with 400 MEDIA_EMPTY.
	document := message.UploadedDocument(inputFile, styling.Plain(request.Caption)).
		Filename(request.Name).
		MIME("video/mp4").
		NosoundVideo(true)
	video := document.Video().
		Duration(time.Duration(request.Metadata.DurationSeconds)*time.Second).
		Resolution(request.Metadata.Width, request.Metadata.Height)
	if request.Metadata.SupportsStreaming {
		video.SupportsStreaming()
	}
	return video
}

// prepareUploadRequest fills only the Telegram document filename. Caption is
// intentionally left untouched because an empty caption is a valid explicit
// choice (for example, a source file whose complete name is ".mp4").
func prepareUploadRequest(request UploadRequest) UploadRequest {
	if request.Name == "" {
		request.Name = filepath.Base(request.Path)
	}
	return request
}

func (c *Client) reserveSendSlot(ctx context.Context) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	wait := time.Until(c.lastSend.Add(time.Second))
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.lastSend = time.Now()
	return nil
}
