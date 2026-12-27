package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/diagnostics"
	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

func waitForUploadRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type transferResult struct {
	messageID int
	staged    model.StagedMedia
}

func (c *Controller) uploadJobWithRetryHook(
	ctx context.Context,
	job model.Job,
	channel model.Channel,
	cancel context.CancelFunc,
	onBeforeSend func(),
) (int, error) {
	result, err := c.transferJobWithRetry(ctx, job, channel, cancel, false, onBeforeSend)
	if err != nil {
		return 0, err
	}
	return result.messageID, nil
}

func (c *Controller) stageJobWithRetry(
	ctx context.Context,
	job model.Job,
	channel model.Channel,
	cancel context.CancelFunc,
) (model.StagedMedia, error) {
	result, err := c.transferJobWithRetry(ctx, job, channel, cancel, true, nil)
	if err != nil {
		return model.StagedMedia{}, err
	}
	return result.staged, nil
}

func (c *Controller) transferJobWithRetry(
	ctx context.Context,
	job model.Job,
	channel model.Channel,
	cancel context.CancelFunc,
	stage bool,
	onBeforeSend func(),
) (transferResult, error) {
	stalledRetries := 0
	totalRetries := 0
	maxTotalRetries := max(len(c.uploadRetryDelays)*10, 50)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return transferResult{}, err
		}
		if c.queuePaused() {
			return transferResult{}, errQueuePaused
		}
		if attempt == 0 && c.beforeUploadAttempt != nil {
			c.beforeUploadAttempt(job)
		}

		// Reopen and revalidate the source for every attempt: the file must be
		// unchanged for a resumed upload to be valid, and a fresh handle keeps
		// attempts independent of each other.
		file, metadata, err := openVerifiedJob(job)
		if err != nil {
			return transferResult{}, err
		}
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return transferResult{}, err
		}

		now := time.Now()
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			_ = file.Close()
			return transferResult{}, err
		}
		// Pause may have been requested after the file check. Re-check while
		// holding the same mutex used by Pause so no new request starts between
		// files or retry attempts.
		if c.paused || c.pauseRequested {
			c.mu.Unlock()
			_ = file.Close()
			return transferResult{}, errQueuePaused
		}
		currentIndex := findJobIndexLocked(c.jobs, job.ID)
		if currentIndex < 0 {
			c.mu.Unlock()
			_ = file.Close()
			return transferResult{}, errQueueJobNotRunnable
		}
		current := &c.jobs[currentIndex]
		validState := attempt == 0 && (current.State == model.JobQueued || current.State == model.JobInterrupted) ||
			attempt > 0 && (current.State == model.JobUploading || current.State == model.JobSending)
		if !validState {
			currentState := current.State
			if currentState == model.JobCancelled {
				c.mu.Unlock()
				_ = file.Close()
				return transferResult{}, errQueueJobCancelled
			}
			if attempt == 0 {
				c.mu.Unlock()
				_ = file.Close()
				return transferResult{}, errQueueJobNotRunnable
			}
			c.mu.Unlock()
			_ = file.Close()
			return transferResult{}, fmt.Errorf("任务状态已变为 %s，停止上传", currentState)
		}
		// Continue a partial upload of this file whenever there is one.
		resume := resumeToken(current)
		if !resume.Usable(current.Size) {
			resume = tgtransport.ResumeToken{}
			clearResume(current)
		}
		fileIDBefore := resume.FileID
		partsBefore := resume.Parts
		current.Metadata = metadata
		current.State = model.JobUploading
		current.Uploaded = resume.ResumedBytes()
		current.BytesPerSecond = 0
		if attempt == 0 {
			current.StartedAt = &now
		}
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
		_ = diagnostics.Logf("upload_attempt_start id=%s attempt=%d retry=%d stage=%t", job.ID, attemptID, stalledRetries, stage)
		if err := c.persist(); err != nil {
			_ = file.Close()
			return transferResult{}, fmt.Errorf("%w：保存上传状态失败：%v", errQueuePersistenceLost, err)
		}
		// Persist can overlap a Pause or CancelAll call. Treat this locked check
		// as the attempt's start boundary: an intent recorded before it prevents
		// a new Telegram request; an intent recorded afterwards applies the
		// existing soft-pause/cancel semantics to an already-started attempt.
		c.mu.Lock()
		ctxErr := ctx.Err()
		paused := c.paused || c.pauseRequested
		if ctxErr != nil || paused {
			if c.activeID == job.ID && c.activeAttempt == attemptID {
				c.activeAttempt = 0
			}
		}
		c.mu.Unlock()
		if ctxErr != nil {
			_ = file.Close()
			return transferResult{}, ctxErr
		}
		if paused {
			_ = file.Close()
			return transferResult{}, errQueuePaused
		}

		gateway := c.currentGateway()
		if gateway == nil {
			err = tgtransport.ErrNotConnected
		} else {
			caption := ""
			if !stage {
				caption = effectiveSingleCaption(job)
			}
			request := tgtransport.UploadRequest{
				Channel:  channel,
				Path:     job.Path,
				File:     file,
				Name:     job.Name,
				Caption:  caption,
				RandomID: job.RandomID,
				Metadata: metadata,
				Resume:   resume,
				OnCheckpoint: func(token tgtransport.ResumeToken) {
					c.applyCheckpoint(job.ID, attemptID, token)
				},
				OnRepair: func(done, total int64) {
					c.applyRepairProgress(job.ID, attemptID, done, total)
				},
			}
			onProgress := func(progress model.Progress) {
				c.applyProgressForAttempt(job.ID, attemptID, progress)
			}
			if stage {
				albumGateway, ok := gateway.(tgtransport.AlbumGateway)
				if !ok {
					err = errors.New("当前传输层不支持合并上传")
				} else {
					var staged model.StagedMedia
					staged, err = albumGateway.StageVideo(ctx, request, onProgress)
					if err == nil {
						_ = file.Close()
						return transferResult{staged: staged}, nil
					}
				}
			} else {
				request.BeforeSend = func() error {
					if err := c.prepareSendForAttempt(job.ID, attemptID); err != nil {
						return err
					}
					if onBeforeSend != nil {
						onBeforeSend()
					}
					return nil
				}
				var messageID int
				messageID, err = gateway.UploadVideo(ctx, request, onProgress)
				if err == nil {
					// A read-only file close failure after Telegram confirmed the send
					// must not turn a successful message into a retryable failure.
					_ = file.Close()
					return transferResult{messageID: messageID}, nil
				}
			}
		}
		_ = file.Close()
		c.mu.Lock()
		if c.activeID == job.ID && c.activeAttempt == attemptID {
			c.activeAttempt = 0
		}
		madeProgress := false
		if currentIdx := findJobIndexLocked(c.jobs, job.ID); currentIdx >= 0 {
			cur := &c.jobs[currentIdx]
			if cur.UploadParts > partsBefore || (cur.UploadFileID != 0 && cur.UploadFileID != fileIDBefore && cur.UploadParts > 0) {
				madeProgress = true
			}
		}
		c.mu.Unlock()

		if !isRetryableUploadError(ctx, err) {
			return transferResult{}, err
		}
		if len(c.uploadRetryDelays) == 0 {
			return transferResult{}, err
		}
		if madeProgress {
			stalledRetries = 0
		}
		if stalledRetries >= len(c.uploadRetryDelays) {
			return transferResult{}, fmt.Errorf("自动重试 %d 次后仍失败：%w", len(c.uploadRetryDelays), err)
		}
		if totalRetries >= maxTotalRetries {
			return transferResult{}, fmt.Errorf("自动重试 %d 次后仍未完成：%w", totalRetries, err)
		}

		delay := c.uploadRetryDelays[stalledRetries]
		stalledRetries++
		totalRetries++
		_ = diagnostics.Logf(
			"upload_retry_wait id=%s retry=%d max_retries=%d total_retries=%d progressed=%t delay_ms=%d error_type=%T error=%q",
			job.ID,
			stalledRetries,
			len(c.uploadRetryDelays),
			totalRetries,
			madeProgress,
			delay.Milliseconds(),
			err,
			diagnostics.SummarizeError(err),
		)
		if err := c.waitBeforeUploadRetry(ctx, job.ID, err, delay, stalledRetries); err != nil {
			return transferResult{}, err
		}
	}
}

func (c *Controller) waitBeforeUploadRetry(
	ctx context.Context,
	jobID string,
	uploadErr error,
	delay time.Duration,
	retryNumber int,
) error {
	retryMessage := fmt.Sprintf(
		"连接中断，%s 后自动重试（%d/%d）：%v",
		formatRetryDelay(delay),
		retryNumber,
		len(c.uploadRetryDelays),
		uploadErr,
	)

	c.mu.Lock()
	if c.paused || c.pauseRequested {
		c.mu.Unlock()
		return errQueuePaused
	}
	if findJobIndexLocked(c.jobs, jobID) < 0 {
		c.mu.Unlock()
		return errors.New("上传队列在重试期间发生了变化")
	}
	current := findJobIndexLocked(c.jobs, jobID)
	var resumed int64
	if token := resumeToken(&c.jobs[current]); token.Usable(c.jobs[current].Size) {
		resumed = token.ResumedBytes()
	}
	c.jobs[current].State = model.JobUploading
	c.jobs[current].Uploaded = resumed
	c.jobs[current].BytesPerSecond = 0
	c.jobs[current].Note = ""
	c.jobs[current].Error = retryMessage
	c.queueRevision++
	c.retryWaitActive = true
	c.notifyLocked()
	c.mu.Unlock()

	if err := c.persist(); err != nil {
		c.mu.Lock()
		c.retryWaitActive = false
		c.mu.Unlock()
		return fmt.Errorf("%w：保存重试状态失败：%v", errQueuePersistenceLost, err)
	}

	wait := c.uploadRetryWait
	if wait == nil {
		wait = waitForUploadRetry
	}
	waitErr := wait(ctx, delay)
	c.mu.Lock()
	c.retryWaitActive = false
	paused := c.paused || c.pauseRequested
	c.mu.Unlock()
	if waitErr != nil {
		return waitErr
	}
	if paused {
		return errQueuePaused
	}
	return nil
}

func formatRetryDelay(delay time.Duration) string {
	if delay%time.Second == 0 {
		return fmt.Sprintf("%d 秒", int(delay/time.Second))
	}
	return delay.String()
}

func isRetryableUploadError(ctx context.Context, err error) bool {
	if err == nil || errors.Is(err, tgtransport.ErrSendOutcomeUnknown) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		// A caller cancellation is deliberate. A transport-internal
		// cancellation while our job context is still live is safe to retry
		// because UploadVideo wraps every messages.sendMedia error as an
		// unknown outcome before it reaches this controller.
		return ctx.Err() == nil
	}
	if errors.Is(err, tgtransport.ErrNotConnected) || errors.Is(err, tgtransport.ErrUploadData) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr)
}
