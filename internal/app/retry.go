package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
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
	messageID  int
	staged     model.StagedMedia
	uploadSize int64
}

func (c *Controller) uploadJobWithRetryHook(
	ctx context.Context,
	job model.Job,
	channel model.Channel,
	cancel context.CancelFunc,
	onBeforeSend func(),
) (int, int64, error) {
	result, err := c.transferJobWithRetry(ctx, job, channel, cancel, false, onBeforeSend)
	if err != nil {
		return 0, 0, err
	}
	return result.messageID, result.uploadSize, nil
}

func (c *Controller) stageJobWithRetry(
	ctx context.Context,
	job model.Job,
	channel model.Channel,
	cancel context.CancelFunc,
) (model.StagedMedia, int64, error) {
	result, err := c.transferJobWithRetry(ctx, job, channel, cancel, true, nil)
	if err != nil {
		return model.StagedMedia{}, 0, err
	}
	return result.staged, result.uploadSize, nil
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
	var cachedConverted *preparedJobInput
	defer func() {
		cachedConverted.cleanup()
	}()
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

		// Quick pre-check before touching the filesystem or converting images.
		c.mu.RLock()
		preIdx := findJobIndexLocked(c.jobs, job.ID)
		var preState model.JobState
		if preIdx >= 0 {
			preState = c.jobs[preIdx].State
		}
		c.mu.RUnlock()
		if preIdx < 0 {
			return transferResult{}, errQueueJobNotRunnable
		}
		preValid := attempt == 0 && (preState == model.JobQueued || preState == model.JobInterrupted) ||
			attempt > 0 && (preState == model.JobUploading || preState == model.JobSending)
		if !preValid {
			if preState == model.JobCancelled {
				return transferResult{}, errQueueJobCancelled
			}
			if attempt == 0 {
				return transferResult{}, errQueueJobNotRunnable
			}
			return transferResult{}, fmt.Errorf("任务状态已变为 %s，停止上传", preState)
		}

		// Reopen and revalidate the source for every attempt; reuse any
		// converted photo temp file created within this call if the original
		// file metadata is unchanged.
		var input *preparedJobInput
		if cachedConverted != nil && cachedConverted.tempPath != "" {
			if info, statErr := os.Lstat(job.Path); statErr == nil && info.Mode().IsRegular() && info.Size() == job.Size && info.ModTime().Equal(job.ModTime) {
				if tmpFile, openErr := os.Open(cachedConverted.tempPath); openErr == nil {
					input = &preparedJobInput{
						file:       tmpFile,
						imageMeta:  cachedConverted.imageMeta,
						uploadName: cachedConverted.uploadName,
						uploadSize: cachedConverted.uploadSize,
					}
				}
			}
		}
		if input == nil {
			var openErr error
			input, openErr = openVerifiedJob(ctx, job)
			if openErr != nil {
				return transferResult{}, openErr
			}
			if input.tempPath != "" {
				cachedConverted.cleanup()
				cachedConverted = &preparedJobInput{
					imageMeta:  input.imageMeta,
					uploadName: input.uploadName,
					uploadSize: input.uploadSize,
					tempPath:   input.tempPath,
				}
				input.tempPath = ""
			}
		}
		if err := ctx.Err(); err != nil {
			input.cleanup()
			return transferResult{}, err
		}

		now := time.Now()
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			input.cleanup()
			return transferResult{}, err
		}
		// Pause may have been requested after the file check. Re-check while
		// holding the same mutex used by Pause so no new request starts between
		// files or retry attempts.
		if c.paused || c.pauseRequested {
			c.mu.Unlock()
			input.cleanup()
			return transferResult{}, errQueuePaused
		}
		currentIndex := findJobIndexLocked(c.jobs, job.ID)
		if currentIndex < 0 {
			c.mu.Unlock()
			input.cleanup()
			return transferResult{}, errQueueJobNotRunnable
		}
		current := &c.jobs[currentIndex]
		validState := attempt == 0 && (current.State == model.JobQueued || current.State == model.JobInterrupted) ||
			attempt > 0 && (current.State == model.JobUploading || current.State == model.JobSending)
		if !validState {
			currentState := current.State
			if currentState == model.JobCancelled {
				c.mu.Unlock()
				input.cleanup()
				return transferResult{}, errQueueJobCancelled
			}
			if attempt == 0 {
				c.mu.Unlock()
				input.cleanup()
				return transferResult{}, errQueueJobNotRunnable
			}
			c.mu.Unlock()
			input.cleanup()
			return transferResult{}, fmt.Errorf("任务状态已变为 %s，停止上传", currentState)
		}
		// Continue a partial upload of this file whenever there is one.
		resume := resumeToken(current)
		if input.uploadSize != current.Size || !resume.Usable(current.Size) {
			resume = tgtransport.ResumeToken{}
			clearResume(current)
		}
		fileIDBefore := resume.FileID
		partsBefore := resume.Parts
		current.Metadata = input.metadata
		latestCaption := effectiveSingleCaption(*current)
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
			input.cleanup()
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
			input.cleanup()
			return transferResult{}, ctxErr
		}
		if paused {
			input.cleanup()
			return transferResult{}, errQueuePaused
		}

		var err error
		gateway := c.currentGateway()
		if gateway == nil {
			err = tgtransport.ErrNotConnected
		} else {
			caption := ""
			if !stage {
				caption = latestCaption
			}
			request := tgtransport.UploadRequest{
				Channel:       channel,
				Path:          job.Path,
				File:          input.file,
				Name:          input.uploadName,
				Caption:       caption,
				RandomID:      job.RandomID,
				Metadata:      input.metadata,
				MediaKind:     job.EffectiveMediaKind(),
				ImageSendMode: job.EffectiveImageSendMode(),
				ImageMetadata: input.imageMeta,
				Resume:        resume,
				OnCheckpoint: func(token tgtransport.ResumeToken) {
					c.applyCheckpoint(job.ID, attemptID, token)
				},
				OnRepair: func(done, total int64) {
					c.applyRepairProgress(job.ID, attemptID, done, total)
				},
			}
			onProgress := func(progress model.Progress) {
				c.applyProgressForAttempt(job.ID, attemptID, scaleProgressToJob(progress, input.uploadSize, job.Size))
			}
			if stage {
				albumGateway, ok := gateway.(tgtransport.AlbumGateway)
				if !ok {
					err = errors.New("当前传输层不支持合并上传")
				} else {
					var staged model.StagedMedia
					staged, err = albumGateway.StageVideo(ctx, request, onProgress)
					if err == nil {
						uploadSize := input.uploadSize
						input.cleanup()
						return transferResult{staged: staged, uploadSize: uploadSize}, nil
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
					uploadSize := input.uploadSize
					input.cleanup()
					return transferResult{messageID: messageID, uploadSize: uploadSize}, nil
				}
			}
		}
		input.cleanup()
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
