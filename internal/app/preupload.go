package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/diagnostics"
	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

type preuploadHandle struct {
	controller   *Controller
	jobID        string
	size         int64
	modTime      time.Time
	channelID    int64
	began        time.Time
	finished     time.Time
	resumedBytes int64
	cancel       context.CancelFunc
	done         chan struct{}

	prepared *tgtransport.PreparedUpload
	err      error
	metadata model.VideoMetadata
	resume   tgtransport.ResumeToken

	progMu       sync.Mutex
	onProgress   func(model.Progress)
	lastProgress *model.Progress

	ckptMu     sync.Mutex
	onCKPT     func(tgtransport.ResumeToken)
	lastResume *tgtransport.ResumeToken
}

func (h *preuploadHandle) matches(job model.Job, channel model.Channel) bool {
	return h != nil &&
		h.jobID == job.ID &&
		h.size == job.Size &&
		h.modTime.Equal(job.ModTime) &&
		h.channelID == channel.ID
}

func (h *preuploadHandle) reportProgress(p model.Progress) {
	h.progMu.Lock()
	cp := p
	h.lastProgress = &cp
	cb := h.onProgress
	h.progMu.Unlock()
	if cb != nil {
		cb(p)
	}
}

func (h *preuploadHandle) adoptProgress(cb func(model.Progress)) {
	h.progMu.Lock()
	h.onProgress = cb
	var last *model.Progress
	if h.lastProgress != nil {
		cp := *h.lastProgress
		last = &cp
	}
	h.progMu.Unlock()
	if cb != nil && last != nil {
		cb(*last)
	}
}

func (h *preuploadHandle) reportCheckpoint(token tgtransport.ResumeToken) {
	h.ckptMu.Lock()
	cp := token
	h.lastResume = &cp
	cb := h.onCKPT
	h.ckptMu.Unlock()
	if cb != nil {
		cb(token)
	}
}

func (h *preuploadHandle) adoptCheckpoint(cb func(tgtransport.ResumeToken)) {
	h.ckptMu.Lock()
	h.onCKPT = cb
	var last *tgtransport.ResumeToken
	if h.lastResume != nil {
		cp := *h.lastResume
		last = &cp
	}
	h.ckptMu.Unlock()
	if cb != nil && last != nil {
		cb(*last)
	}
}

func (h *preuploadHandle) abort() {
	if h == nil {
		return
	}
	h.cancel()
	h.controller.clearLookaheadCancel(h.cancel)
	<-h.done
}

func (c *Controller) clearLookaheadCancel(cancel context.CancelFunc) {
	// Cancel funcs cannot be compared directly; clear unconditionally when
	// exiting lookahead. Callers ensure at most one lookahead runs at a time.
	_ = cancel
	c.mu.Lock()
	c.lookaheadCancel = nil
	c.mu.Unlock()
}

func (c *Controller) startLookahead(parentCtx context.Context, job model.Job, channel model.Channel, preGateway tgtransport.PreuploadGateway) *preuploadHandle {
	ctx, cancel := context.WithCancel(parentCtx)
	resume := resumeToken(&job)
	if !resume.Usable(job.Size) {
		resume = tgtransport.ResumeToken{}
	}
	h := &preuploadHandle{
		controller:   c,
		jobID:        job.ID,
		size:         job.Size,
		modTime:      job.ModTime,
		channelID:    channel.ID,
		began:        time.Now(),
		resumedBytes: resume.ResumedBytes(),
		resume:       resume,
		cancel:       cancel,
		done:         make(chan struct{}),
	}
	c.setLookaheadCancel(cancel)
	_ = diagnostics.Logf("lookahead_start id=%s name=%q size=%d", job.ID, job.Name, job.Size)

	go func() {
		defer close(h.done)
		defer c.clearLookaheadCancel(cancel)

		file, metadata, err := openVerifiedJob(job)
		if err != nil {
			h.err = err
			h.finished = time.Now()
			return
		}
		defer func() { _ = file.Close() }()

		h.metadata = metadata

		request := tgtransport.UploadRequest{
			Channel:      channel,
			Path:         job.Path,
			File:         file,
			Name:         job.Name,
			RandomID:     job.RandomID,
			Metadata:     metadata,
			Resume:       resume,
			OnCheckpoint: h.reportCheckpoint,
		}
		prepared, err := preGateway.PreuploadVideo(ctx, request, h.reportProgress)
		h.prepared = prepared
		h.err = err
		h.finished = time.Now()
		_ = diagnostics.Logf(
			"lookahead_end id=%s name=%q success=%t elapsed=%s error=%q",
			job.ID, job.Name, err == nil, formatElapsed(h.finished.Sub(h.began)), diagnostics.SummarizeError(err),
		)
	}()
	return h
}

// peekNextSingle returns the runnable job immediately following currentID if
// it is eligible to send as a standalone message.
func (c *Controller) peekNextSingle(currentID string) (model.Job, model.Channel, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.paused || c.pauseRequested || c.cancelAllRequested {
		return model.Job{}, model.Channel{}, false
	}
	seenCurrent := false
	for i := range c.jobs {
		job := c.jobs[i]
		if job.ID == currentID {
			seenCurrent = true
			continue
		}
		if !seenCurrent {
			continue
		}
		if job.State != model.JobQueued && job.State != model.JobInterrupted {
			continue
		}
		if job.GroupID != "" {
			// Do not speculatively pre-upload an album member as a single message.
			return model.Job{}, model.Channel{}, false
		}
		return job, c.channel, true
	}
	return model.Job{}, model.Channel{}, false
}

// commitLookaheadJob adopts a running or completed lookahead pre-upload for job
// and submits it in order. Returns (messageID, effectiveElapsed, used, err):
// when used is false, no message was submitted and the caller should fall back
// to uploadJobWithRetry.
func (c *Controller) commitLookaheadJob(
	ctx context.Context,
	job model.Job,
	channel model.Channel,
	cancel context.CancelFunc,
	h *preuploadHandle,
	preGateway tgtransport.PreuploadGateway,
	onBeforeSend func(),
) (int, time.Duration, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, false, err
	}
	if c.queuePaused() {
		return 0, 0, false, errQueuePaused
	}

	now := time.Now()
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return 0, 0, false, err
	}
	if c.paused || c.pauseRequested {
		c.mu.Unlock()
		return 0, 0, false, errQueuePaused
	}
	currentIndex := findJobIndexLocked(c.jobs, job.ID)
	if currentIndex < 0 {
		c.mu.Unlock()
		return 0, 0, false, errQueueJobNotRunnable
	}
	current := &c.jobs[currentIndex]
	if current.State != model.JobQueued && current.State != model.JobInterrupted {
		if current.State == model.JobCancelled {
			c.mu.Unlock()
			return 0, 0, false, errQueueJobCancelled
		}
		c.mu.Unlock()
		return 0, 0, false, errQueueJobNotRunnable
	}
	current.State = model.JobUploading
	current.Uploaded = h.resumedBytes
	current.BytesPerSecond = 0
	current.StartedAt = &now
	current.Error = ""
	current.Note = ""
	c.activeID = job.ID
	c.activeCancel = cancel
	c.attemptRevision++
	attemptID := c.attemptRevision
	c.activeAttempt = attemptID
	c.retryWaitActive = false
	c.queueRevision++
	c.notifyLocked()
	c.mu.Unlock()

	if err := c.persist(); err != nil {
		return 0, 0, true, fmt.Errorf("%w：保存上传状态失败：%v", errQueuePersistenceLost, err)
	}

	h.adoptCheckpoint(func(token tgtransport.ResumeToken) {
		c.applyCheckpoint(job.ID, attemptID, token)
	})
	h.adoptProgress(func(p model.Progress) {
		c.applyProgressForAttempt(job.ID, attemptID, p)
	})

	// Wait for the lookahead transfer to finish, cancelling it immediately if
	// the active job context is cancelled (PauseNow / CancelJob / CancelAll).
	select {
	case <-h.done:
	case <-ctx.Done():
		h.cancel()
		<-h.done
		return 0, time.Since(h.began), true, ctx.Err()
	}

	if h.err != nil || h.prepared == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return 0, time.Since(h.began), true, ctx.Err()
		}
		// Pre-upload failed before submission; restore queued state cleanly and
		// let the normal retry loop handle it.
		c.mu.Lock()
		if idx := findJobIndexLocked(c.jobs, job.ID); idx >= 0 && c.jobs[idx].State == model.JobUploading {
			c.jobs[idx].State = model.JobQueued
			c.jobs[idx].BytesPerSecond = 0
			c.jobs[idx].Note = ""
			c.queueRevision++
			c.notifyLocked()
		}
		if c.activeID == job.ID && c.activeAttempt == attemptID {
			c.activeAttempt = 0
		}
		c.mu.Unlock()
		return 0, 0, false, nil
	}

	// Re-read the latest job snapshot so caption edits made while the previous
	// video was uploading take effect for this submission.
	c.mu.Lock()
	idx := findJobIndexLocked(c.jobs, job.ID)
	if idx < 0 {
		c.mu.Unlock()
		return 0, time.Since(h.began), true, errQueueJobNotRunnable
	}
	latestJob := c.jobs[idx]
	latestJob.Metadata = h.metadata
	c.jobs[idx].Metadata = h.metadata
	c.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return 0, time.Since(h.began), true, err
	}
	if c.queuePaused() {
		return 0, time.Since(h.began), true, errQueuePaused
	}

	commitBegan := time.Now()
	request := tgtransport.UploadRequest{
		Channel:  channel,
		Path:     latestJob.Path,
		Name:     latestJob.Name,
		Caption:  effectiveSingleCaption(latestJob),
		RandomID: latestJob.RandomID,
		Metadata: h.metadata,
		Resume:   h.resume,
		OnCheckpoint: func(token tgtransport.ResumeToken) {
			c.applyCheckpoint(job.ID, attemptID, token)
		},
		OnRepair: func(done, total int64) {
			c.applyRepairProgress(job.ID, attemptID, done, total)
		},
		BeforeSend: func() error {
			if err := c.prepareSendForAttempt(job.ID, attemptID); err != nil {
				return err
			}
			if onBeforeSend != nil {
				onBeforeSend()
			}
			return nil
		},
	}
	messageID, err := preGateway.CommitPreparedVideo(ctx, h.prepared, request)
	commitElapsed := time.Since(commitBegan)
	transferElapsed := h.finished.Sub(h.began)
	if transferElapsed < 0 {
		transferElapsed = 0
	}
	totalElapsed := transferElapsed + commitElapsed
	if err == nil {
		return messageID, totalElapsed, true, nil
	}
	// If submission failed cleanly before any message was created (e.g. missing
	// parts or persistence/cancellation), let the normal path handle errors.
	if errors.Is(err, tgtransport.ErrUploadData) && ctx.Err() == nil && !c.queuePaused() {
		c.mu.Lock()
		if cur := findJobIndexLocked(c.jobs, job.ID); cur >= 0 && c.jobs[cur].State == model.JobUploading {
			c.jobs[cur].State = model.JobQueued
			c.jobs[cur].BytesPerSecond = 0
			c.jobs[cur].Note = ""
			c.queueRevision++
			c.notifyLocked()
		}
		if c.activeID == job.ID && c.activeAttempt == attemptID {
			c.activeAttempt = 0
		}
		c.mu.Unlock()
		return 0, 0, false, nil
	}
	return 0, totalElapsed, true, err
}
