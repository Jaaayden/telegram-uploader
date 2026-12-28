package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/diagnostics"
	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

const stagedMediaLegacyRefreshAge = 30 * time.Minute

type stagedTransfer struct {
	bytes   int64
	elapsed time.Duration
}

// shouldRestageInvalidAlbumMedia decides whether a MEDIA_EMPTY or
// DOCUMENT_INVALID rejection justifies re-uploading staged album members.
// Freshly staged videos created with PreserveVideo=true (NosoundVideo=true)
// must not trigger a pointless identical re-upload loop.
func shouldRestageInvalidAlbumMedia(members []model.Job, now time.Time) bool {
	for _, member := range members {
		if member.Staged == nil || member.Staged.StagedAt == nil {
			return true
		}
		if member.EffectiveMediaKind() == model.MediaVideo && member.Staged.EffectiveKind() == model.StagedDocument && !member.Staged.PreserveVideo {
			return true
		}
		if now.Sub(*member.Staged.StagedAt) >= stagedMediaLegacyRefreshAge {
			return true
		}
	}
	return false
}

func albumSendingNote(count int) string {
	if count > 1 {
		return "正在合并发送…"
	}
	return "正在提交频道消息…"
}

func collectRunnableGroupLocked(jobs []model.Job, groupID string) []model.Job {
	if groupID == "" {
		return nil
	}
	var members []model.Job
	for i := range jobs {
		job := jobs[i]
		if job.GroupID != groupID {
			continue
		}
		if job.State == model.JobQueued || job.State == model.JobInterrupted {
			members = append(members, job)
			if len(members) == model.MaxAlbumSize {
				break
			}
		}
	}
	return members
}

func (c *Controller) runStageAlbumBatch(
	ctx context.Context,
	groupID string,
	batch []model.Job,
	channel model.Channel,
	concurrency int,
	stagedMetrics map[string]stagedTransfer,
	stagedMetricsMu *sync.Mutex,
) bool {
	if len(batch) == 0 {
		return true
	}
	workers := min(max(concurrency, 1), len(batch))
	batchCtx, batchCancel := context.WithCancel(ctx)
	defer batchCancel()

	jobsCh := make(chan model.Job)
	var (
		wg        sync.WaitGroup
		stopMu    sync.Mutex
		fatalStop bool
	)
	markFatal := func() {
		stopMu.Lock()
		fatalStop = true
		stopMu.Unlock()
		batchCancel()
	}

	_ = diagnostics.Logf("album_stage_batch_start group=%s count=%d workers=%d", groupID, len(batch), workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobsCh {
				if batchCtx.Err() != nil || c.queuePaused() || c.cancelAllRequestedLocked() {
					return
				}
				if fatal := c.stageBatchMember(batchCtx, job, channel, stagedMetrics, stagedMetricsMu); fatal {
					markFatal()
					return
				}
			}
		}()
	}

feed:
	for _, job := range batch {
		if batchCtx.Err() != nil || c.queuePaused() || c.cancelAllRequestedLocked() {
			break
		}
		select {
		case jobsCh <- job:
		case <-batchCtx.Done():
			break feed
		}
	}
	close(jobsCh)
	wg.Wait()

	stopMu.Lock()
	stopped := fatalStop
	stopMu.Unlock()
	if stopped || ctx.Err() != nil || c.queuePaused() || c.cancelAllRequestedLocked() {
		return false
	}
	return true
}

func (c *Controller) stageBatchMember(
	batchCtx context.Context,
	job model.Job,
	channel model.Channel,
	stagedMetrics map[string]stagedTransfer,
	stagedMetricsMu *sync.Mutex,
) (fatal bool) {
	memberCtx, memberCancel := context.WithCancel(batchCtx)
	defer memberCancel()

	jobBegan := time.Now()
	stalledRetries := 0
	totalRetries := 0
	maxTotalRetries := max(len(c.uploadRetryDelays)*10, 50)
	var activeAttempt uint64
	var cachedConverted *preparedJobInput
	defer func() {
		cachedConverted.cleanup()
	}()

	finishRemovalLoop := func() {
		for {
			c.mu.Lock()
			_, pending := c.pendingRemoval[job.ID]
			if !pending {
				delete(c.activeJobs, job.ID)
				delete(c.cancelledJobs, job.ID)
				c.syncActiveSummaryLocked()
				c.notifyLocked()
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
			if removeErr := c.removeAfterTerminalPersist(job.ID); removeErr != nil {
				c.setPersistenceError(removeErr)
				c.mu.Lock()
				delete(c.activeJobs, job.ID)
				delete(c.cancelledJobs, job.ID)
				c.syncActiveSummaryLocked()
				c.notifyLocked()
				c.mu.Unlock()
				return
			}
		}
	}
	defer finishRemovalLoop()

	var (
		staged       model.StagedMedia
		uploadedSize int64
		err          error
	)
	for attempt := 0; ; attempt++ {
		if err = memberCtx.Err(); err != nil {
			break
		}
		if c.queuePaused() {
			err = errQueuePaused
			break
		}
		if attempt == 0 && c.beforeUploadAttempt != nil {
			c.beforeUploadAttempt(job)
		}

		// Quick pre-check before touching the filesystem or running conversion.
		c.mu.RLock()
		preIdx := findJobIndexLocked(c.jobs, job.ID)
		var preState model.JobState
		if preIdx >= 0 {
			preState = c.jobs[preIdx].State
		}
		c.mu.RUnlock()
		if preIdx < 0 {
			err = errQueueJobNotRunnable
			break
		}
		preValid := attempt == 0 && (preState == model.JobQueued || preState == model.JobInterrupted) ||
			attempt > 0 && (preState == model.JobUploading || preState == model.JobQueued)
		if !preValid {
			if preState == model.JobCancelled {
				err = errQueueJobCancelled
			} else if attempt == 0 {
				err = errQueueJobNotRunnable
			} else {
				err = fmt.Errorf("任务状态已变为 %s，停止上传", preState)
			}
			break
		}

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
			input, openErr = openVerifiedJob(memberCtx, job)
			if openErr != nil {
				err = openErr
				break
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
		if err = memberCtx.Err(); err != nil {
			input.cleanup()
			break
		}

		now := time.Now()
		c.mu.Lock()
		if err = memberCtx.Err(); err != nil {
			c.mu.Unlock()
			input.cleanup()
			break
		}
		if c.paused || c.pauseRequested {
			c.mu.Unlock()
			input.cleanup()
			err = errQueuePaused
			break
		}
		currentIndex := findJobIndexLocked(c.jobs, job.ID)
		if currentIndex < 0 {
			c.mu.Unlock()
			input.cleanup()
			err = errQueueJobNotRunnable
			break
		}
		current := &c.jobs[currentIndex]
		validState := attempt == 0 && (current.State == model.JobQueued || current.State == model.JobInterrupted) ||
			attempt > 0 && (current.State == model.JobUploading || current.State == model.JobQueued)
		if !validState {
			currentState := current.State
			c.mu.Unlock()
			input.cleanup()
			if currentState == model.JobCancelled {
				err = errQueueJobCancelled
			} else if attempt == 0 {
				err = errQueueJobNotRunnable
			} else {
				err = fmt.Errorf("任务状态已变为 %s，停止上传", currentState)
			}
			break
		}
		current.Metadata = input.metadata
		current.State = model.JobUploading
		current.Uploaded = 0
		current.BytesPerSecond = 0
		if attempt == 0 {
			current.StartedAt = &now
		}
		current.Error = ""
		current.Note = ""
		c.attemptRevision++
		attemptID := c.attemptRevision
		activeAttempt = attemptID
		c.activeJobs[job.ID] = &activeJobState{
			attempt: attemptID,
			cancel:  memberCancel,
		}
		c.syncActiveSummaryLocked()
		c.queueRevision++
		c.notifyLocked()
		c.mu.Unlock()

		_ = diagnostics.Logf("upload_attempt_start id=%s attempt=%d retry=%d stage=true batch=true", job.ID, attemptID, stalledRetries)
		if persistErr := c.persist(); persistErr != nil {
			input.cleanup()
			err = fmt.Errorf("%w：保存上传状态失败：%v", errQueuePersistenceLost, persistErr)
			break
		}

		c.mu.Lock()
		ctxErr := memberCtx.Err()
		paused := c.paused || c.pauseRequested
		_, cancelled := c.cancelledJobs[job.ID]
		c.mu.Unlock()
		if ctxErr != nil {
			input.cleanup()
			err = ctxErr
			break
		}
		if cancelled {
			input.cleanup()
			err = context.Canceled
			break
		}
		if paused {
			input.cleanup()
			err = errQueuePaused
			break
		}

		gateway := c.currentGateway()
		albumGateway, ok := gateway.(tgtransport.AlbumGateway)
		if gateway == nil {
			err = tgtransport.ErrNotConnected
		} else if !ok {
			err = errors.New("当前传输层不支持合并上传")
		} else {
			request := tgtransport.UploadRequest{
				Channel:       channel,
				Path:          job.Path,
				File:          input.file,
				Name:          input.uploadName,
				RandomID:      job.RandomID,
				Metadata:      input.metadata,
				MediaKind:     job.EffectiveMediaKind(),
				ImageSendMode: job.EffectiveImageSendMode(),
				ImageMetadata: input.imageMeta,
			}
			onProgress := func(progress model.Progress) {
				c.applyProgressForAttempt(job.ID, attemptID, scaleProgressToJob(progress, input.uploadSize, job.Size))
			}
			staged, err = albumGateway.StageVideo(memberCtx, request, onProgress)
			uploadedSize = input.uploadSize
		}
		input.cleanup()
		if err == nil {
			break
		}

		if !isRetryableUploadError(memberCtx, err) || len(c.uploadRetryDelays) == 0 {
			break
		}
		if stalledRetries >= len(c.uploadRetryDelays) {
			err = fmt.Errorf("自动重试 %d 次后仍失败：%w", len(c.uploadRetryDelays), err)
			break
		}
		if totalRetries >= maxTotalRetries {
			err = fmt.Errorf("自动重试 %d 次后仍未完成：%w", totalRetries, err)
			break
		}
		delay := c.uploadRetryDelays[stalledRetries]
		stalledRetries++
		totalRetries++
		retryMessage := fmt.Sprintf(
			"连接中断，%s 后自动重试（%d/%d）：%v",
			formatRetryDelay(delay),
			stalledRetries,
			len(c.uploadRetryDelays),
			err,
		)
		c.mu.Lock()
		if c.paused || c.pauseRequested {
			c.mu.Unlock()
			err = errQueuePaused
			break
		}
		if _, cancelled := c.cancelledJobs[job.ID]; cancelled {
			c.mu.Unlock()
			err = context.Canceled
			break
		}
		if idx := findJobIndexLocked(c.jobs, job.ID); idx >= 0 {
			c.jobs[idx].State = model.JobUploading
			c.jobs[idx].Uploaded = 0
			c.jobs[idx].BytesPerSecond = 0
			c.jobs[idx].Note = ""
			c.jobs[idx].Error = retryMessage
		}
		if st, ok := c.activeJobs[job.ID]; ok {
			st.retryWait = true
		}
		c.syncActiveSummaryLocked()
		c.queueRevision++
		c.notifyLocked()
		c.mu.Unlock()

		if persistErr := c.persist(); persistErr != nil {
			err = fmt.Errorf("%w：保存重试状态失败：%v", errQueuePersistenceLost, persistErr)
			break
		}
		wait := c.uploadRetryWait
		if wait == nil {
			wait = waitForUploadRetry
		}
		waitErr := wait(memberCtx, delay)
		c.mu.Lock()
		if st, ok := c.activeJobs[job.ID]; ok {
			st.retryWait = false
		}
		c.syncActiveSummaryLocked()
		paused = c.paused || c.pauseRequested
		c.mu.Unlock()
		if waitErr != nil {
			if paused && errors.Is(waitErr, context.Canceled) {
				err = errQueuePaused
			} else {
				err = waitErr
			}
			break
		}
		if paused {
			err = errQueuePaused
			break
		}
	}

	jobElapsed := time.Since(jobBegan)
	if err == nil {
		if uploadedSize <= 0 {
			uploadedSize = job.Size
		}
		stagedMetricsMu.Lock()
		stagedMetrics[job.ID] = stagedTransfer{bytes: uploadedSize, elapsed: jobElapsed}
		stagedMetricsMu.Unlock()
		_ = diagnostics.Logf(
			"job_staged id=%s name=%q size=%d sent_bytes=%d elapsed=%s batch=true",
			job.ID, job.Name, job.Size, uploadedSize, formatElapsed(jobElapsed),
		)
		c.mu.Lock()
		if current := findJobIndexLocked(c.jobs, job.ID); current >= 0 {
			c.jobs[current].State = model.JobQueued
			c.jobs[current].Uploaded = c.jobs[current].Size
			c.jobs[current].BytesPerSecond = 0
			c.jobs[current].Staged = cloneStagedMedia(&staged)
			c.jobs[current].Error = ""
			c.jobs[current].Note = ""
			clearResume(&c.jobs[current])
			c.queueRevision++
			c.notifyLocked()
		}
		c.mu.Unlock()
		if persistErr := c.persist(); persistErr != nil {
			c.clearPendingRemoval(job.ID)
			c.setPersistenceError(persistErr)
			return true
		}
		return false
	}

	_ = activeAttempt
	c.mu.Lock()
	_, cancelledSingle := c.cancelledJobs[job.ID]
	cancelAll := c.cancelAllRequested
	paused := c.paused || c.pauseRequested
	interruptedByPauseNow := false
	if st, ok := c.activeJobs[job.ID]; ok {
		interruptedByPauseNow = st.interrupt
	}
	c.mu.Unlock()

	if errors.Is(err, errQueueJobCancelled) || errors.Is(err, errQueueJobNotRunnable) {
		return false
	}
	if errors.Is(err, errQueuePersistenceLost) {
		c.clearPendingRemoval(job.ID)
		_ = c.failJob(job.ID, err)
		return true
	}
	if cancelledSingle || cancelAll || interruptedByPauseNow || errors.Is(err, errQueuePaused) || batchCtx.Err() != nil {
		c.mu.Lock()
		if current := findJobIndexLocked(c.jobs, job.ID); current >= 0 {
			switch {
			case cancelledSingle || cancelAll:
				c.jobs[current].State = model.JobCancelled
				c.jobs[current].Error = ""
			case errors.Is(err, errQueuePaused) && !interruptedByPauseNow:
				c.jobs[current].State = model.JobQueued
				c.jobs[current].Error = ""
			default:
				c.jobs[current].State = model.JobInterrupted
				if paused || interruptedByPauseNow {
					c.jobs[current].Error = "队列已暂停，可重新开始当前任务"
				} else {
					c.jobs[current].Error = "程序关闭或连接中断，可重新开始上传"
				}
			}
			c.jobs[current].BytesPerSecond = 0
			c.jobs[current].Note = ""
			c.queueRevision++
			c.notifyLocked()
		}
		c.mu.Unlock()
		if persistErr := c.persist(); persistErr != nil {
			c.clearPendingRemoval(job.ID)
			c.setPersistenceError(persistErr)
			return true
		}
		if cancelAll || interruptedByPauseNow || batchCtx.Err() != nil {
			return true
		}
		return false
	}

	c.emitLog(model.LogEntry{
		TimeMs:    time.Now().UnixMilli(),
		Kind:      "error",
		JobID:     job.ID,
		Name:      job.Name,
		Size:      job.Size,
		ElapsedMs: jobElapsed.Milliseconds(),
		Summary:   "上传失败（耗时 " + formatElapsed(jobElapsed) + "）：" + err.Error(),
	})
	if persistErr := c.failJob(job.ID, err); persistErr != nil {
		c.clearPendingRemoval(job.ID)
		return true
	}
	return false
}

func (c *Controller) runSendAlbum(
	ctx context.Context,
	groupID string,
	channel model.Channel,
	stats *uploadStats,
	stagedMetrics map[string]stagedTransfer,
	restaged map[string]bool,
) bool {
	for retryIndex := 0; ; retryIndex++ {
		if ctx.Err() != nil || c.queuePaused() {
			return false
		}
		gateway := c.currentGateway()
		albumGateway, ok := gateway.(tgtransport.AlbumGateway)
		if !ok {
			return true
		}

		c.mu.Lock()
		if c.paused || c.pauseRequested || c.cancelAllRequested {
			c.clearActiveBatchLocked()
			c.notifyLocked()
			c.mu.Unlock()
			return false
		}
		members := collectRunnableGroupLocked(c.jobs, groupID)
		if len(members) == 0 {
			c.clearActiveBatchLocked()
			c.notifyLocked()
			c.mu.Unlock()
			return true
		}
		for _, member := range members {
			if member.Staged == nil {
				c.clearActiveBatchLocked()
				c.notifyLocked()
				c.mu.Unlock()
				return true
			}
		}

		batchIDs := make([]string, len(members))
		items := make([]tgtransport.AlbumItem, len(members))
		note := albumSendingNote(len(members))
		albumCaption := effectiveAlbumCaption(members)
		for i, member := range members {
			batchIDs[i] = member.ID
			caption := ""
			if i == 0 {
				caption = albumCaption
			}
			items[i] = tgtransport.AlbumItem{
				Media:    *cloneStagedMedia(member.Staged),
				Caption:  caption,
				RandomID: member.RandomID,
			}
			if idx := findJobIndexLocked(c.jobs, member.ID); idx >= 0 {
				c.jobs[idx].State = model.JobSending
				c.jobs[idx].Uploaded = c.jobs[idx].Size
				c.jobs[idx].BytesPerSecond = 0
				c.jobs[idx].Error = ""
				c.jobs[idx].Note = note
			}
		}
		albumCtx, albumCancel := context.WithCancel(ctx)
		c.activeID = batchIDs[0]
		c.activeBatch = append([]string(nil), batchIDs...)
		c.activeCancel = albumCancel
		c.activeAttempt = 0
		c.retryWaitActive = false
		c.queueRevision++
		c.notifyLocked()
		c.mu.Unlock()

		// Persist JobSending for all album members before messages.sendMultiMedia
		// so a crash during submission recovers every member as JobConfirming.
		if persistErr := c.persist(); persistErr != nil {
			albumCancel()
			c.mu.Lock()
			for _, id := range batchIDs {
				if idx := findJobIndexLocked(c.jobs, id); idx >= 0 && c.jobs[idx].State == model.JobSending {
					c.jobs[idx].State = model.JobQueued
					c.jobs[idx].Note = ""
				}
			}
			c.clearActiveBatchLocked()
			c.queueRevision++
			c.mu.Unlock()
			c.setPersistenceError(persistErr)
			return false
		}

		c.mu.Lock()
		ctxErr := ctx.Err()
		paused := c.paused || c.pauseRequested
		cancelAll := c.cancelAllRequested
		c.mu.Unlock()
		if cancelAll || paused || ctxErr != nil {
			albumCancel()
			c.revertBatchBeforeSubmit(batchIDs, cancelAll, paused, ctxErr != nil)
			return false
		}

		_ = diagnostics.Logf("album_send_start group=%s count=%d", groupID, len(items))
		sendBegan := time.Now()
		messageIDs, err := albumGateway.SendAlbum(albumCtx, channel, items)
		sendElapsed := time.Since(sendBegan)
		albumCancel()

		if err == nil {
			for _, id := range batchIDs {
				delete(restaged, id)
			}
			completed := time.Now()
			share := sendElapsed / time.Duration(len(batchIDs))
			memberStats := make(map[string]struct {
				elapsedMs int64
				avgSpeed  float64
			}, len(members))
			for i, member := range members {
				msgID := 0
				if i < len(messageIDs) {
					msgID = messageIDs[i]
				}
				var sentBytes int64
				var jobElapsed time.Duration
				if metric, hasMetric := stagedMetrics[member.ID]; hasMetric {
					sentBytes = metric.bytes
					jobElapsed = metric.elapsed + share
					delete(stagedMetrics, member.ID)
				}
				avgSpeed := transferRate(sentBytes, jobElapsed)
				elapsedMs := jobElapsed.Milliseconds()
				memberStats[member.ID] = struct {
					elapsedMs int64
					avgSpeed  float64
				}{elapsedMs: elapsedMs, avgSpeed: avgSpeed}
				stats.add(sentBytes, jobElapsed)
				_ = diagnostics.Logf(
					"job_sent id=%s name=%q message_id=%d size=%d sent_bytes=%d finished_at=%q elapsed=%s avg_speed=%s",
					member.ID,
					member.Name,
					msgID,
					member.Size,
					sentBytes,
					formatLocalTime(completed),
					formatElapsed(jobElapsed),
					formatRate(avgSpeed),
				)
				c.emitLog(model.LogEntry{
					TimeMs:    completed.UnixMilli(),
					Kind:      "sent",
					JobID:     member.ID,
					Name:      member.Name,
					Size:      member.Size,
					SentBytes: sentBytes,
					ElapsedMs: elapsedMs,
					AvgSpeed:  avgSpeed,
					Summary: fmt.Sprintf(
						"合并成员上传完成 · 耗时 %s · 均速 %s",
						formatElapsed(jobElapsed),
						formatRate(avgSpeed),
					),
				})
			}
			_ = diagnostics.Logf("album_sent group=%s count=%d elapsed=%s", groupID, len(batchIDs), formatElapsed(sendElapsed))
			c.emitLog(model.LogEntry{
				TimeMs:    completed.UnixMilli(),
				Kind:      "album",
				Name:      members[0].Name,
				ElapsedMs: sendElapsed.Milliseconds(),
				Summary:   fmt.Sprintf("合并发送成功：共 %d 个文件（提交耗时 %s）", len(batchIDs), formatElapsed(sendElapsed)),
			})

			c.mu.Lock()
			for i, id := range batchIDs {
				idx := findJobIndexLocked(c.jobs, id)
				if idx < 0 {
					continue
				}
				msgID := 0
				if i < len(messageIDs) {
					msgID = messageIDs[i]
				}
				ms := memberStats[id]
				c.jobs[idx].State = model.JobSent
				c.jobs[idx].Uploaded = c.jobs[idx].Size
				c.jobs[idx].BytesPerSecond = 0
				c.jobs[idx].MessageID = msgID
				c.jobs[idx].ChannelID = channel.ID
				c.jobs[idx].CompletedAt = &completed
				c.jobs[idx].UploadElapsedMs = ms.elapsedMs
				c.jobs[idx].AvgSpeed = ms.avgSpeed
				c.jobs[idx].Error = ""
				c.jobs[idx].Note = ""
				c.jobs[idx].Staged = nil
				clearResume(&c.jobs[idx])
			}
			c.queueRevision++
			c.notifyLocked()
			c.mu.Unlock()
			if persistErr := c.persist(); persistErr != nil {
				c.clearPendingRemovalsForIDs(batchIDs)
				c.mu.Lock()
				c.clearActiveBatchLocked()
				c.lastError = "消息已发送，但保存本地状态失败：" + persistErr.Error()
				c.notifyLocked()
				c.mu.Unlock()
				return false
			}
			return c.finalizeActiveBatch(batchIDs)
		}

		rpcCode, rpcType := tgtransport.LogErrorFields(err)
		if rpcCode != 0 {
			_ = diagnostics.Logf(
				"album_send_end group=%s name=%q count=%d success=false elapsed=%s error_type=%T rpc_code=%d rpc_type=%q outcome_unknown=%t error=%q",
				groupID,
				members[0].Name,
				len(batchIDs),
				formatElapsed(sendElapsed),
				err,
				rpcCode,
				rpcType,
				errors.Is(err, tgtransport.ErrSendOutcomeUnknown),
				diagnostics.SummarizeError(err),
			)
		} else {
			_ = diagnostics.Logf(
				"album_send_end group=%s name=%q count=%d success=false elapsed=%s error_type=%T outcome_unknown=%t error=%q",
				groupID,
				members[0].Name,
				len(batchIDs),
				formatElapsed(sendElapsed),
				err,
				errors.Is(err, tgtransport.ErrSendOutcomeUnknown),
				diagnostics.SummarizeError(err),
			)
		}

		if errors.Is(err, tgtransport.ErrSendOutcomeUnknown) {
			for _, id := range batchIDs {
				delete(restaged, id)
				delete(stagedMetrics, id)
			}
			confirmMsg := "合并消息可能已经送达；请先检查频道，再选择“已送达”或“重新上传”"
			c.mu.Lock()
			for _, id := range batchIDs {
				if idx := findJobIndexLocked(c.jobs, id); idx >= 0 {
					c.jobs[idx].State = model.JobConfirming
					c.jobs[idx].BytesPerSecond = 0
					c.jobs[idx].Note = ""
					c.jobs[idx].Error = confirmMsg
				}
				delete(c.pendingRemoval, id)
			}
			c.lastError = confirmMsg
			c.clearActiveBatchLocked()
			c.queueRevision++
			c.notifyLocked()
			c.mu.Unlock()
			if persistErr := c.persist(); persistErr != nil {
				c.setPersistenceError(persistErr)
			}
			c.emitLog(model.LogEntry{
				TimeMs:    time.Now().UnixMilli(),
				Kind:      "warn",
				Name:      members[0].Name,
				ElapsedMs: sendElapsed.Milliseconds(),
				Summary:   fmt.Sprintf("合并消息（%d 个文件）提交结果不确定，请先检查频道", len(batchIDs)),
			})
			return false
		}

		staleIdx, staleKind := tgtransport.ClassifyStaleAlbumError(err)
		allowRestage := staleKind == tgtransport.StaleAlbumFileReference ||
			(staleKind == tgtransport.StaleAlbumMediaInvalid && shouldRestageInvalidAlbumMedia(members, time.Now()))
		if allowRestage {
			reason := "file_reference"
			if staleKind == tgtransport.StaleAlbumMediaInvalid {
				reason = "legacy_media_invalid"
			}
			var expiredIDs []string
			if staleIdx >= 0 && staleIdx < len(batchIDs) {
				if !restaged[batchIDs[staleIdx]] {
					expiredIDs = []string{batchIDs[staleIdx]}
				}
			} else {
				for _, id := range batchIDs {
					if !restaged[id] {
						expiredIDs = append(expiredIDs, id)
					}
				}
			}
			if len(expiredIDs) > 0 && ctx.Err() == nil && !c.cancelAllRequestedLocked() {
				for _, id := range expiredIDs {
					restaged[id] = true
					delete(stagedMetrics, id)
				}
				_ = diagnostics.Logf("album_restage group=%s expired=%d reason=%s", groupID, len(expiredIDs), reason)
				expiredSet := make(map[string]struct{}, len(expiredIDs))
				for _, id := range expiredIDs {
					expiredSet[id] = struct{}{}
				}
				c.mu.Lock()
				for _, id := range batchIDs {
					idx := findJobIndexLocked(c.jobs, id)
					if idx < 0 {
						continue
					}
					c.jobs[idx].State = model.JobQueued
					c.jobs[idx].BytesPerSecond = 0
					c.jobs[idx].Note = ""
					c.jobs[idx].Error = ""
					if _, isExpired := expiredSet[id]; isExpired {
						c.jobs[idx].Staged = nil
						c.jobs[idx].Uploaded = 0
						clearResume(&c.jobs[idx])
					}
				}
				c.queueRevision++
				c.notifyLocked()
				c.mu.Unlock()
				if persistErr := c.persist(); persistErr != nil {
					c.clearPendingRemovalsForIDs(batchIDs)
					c.finishActiveBatch()
					c.setPersistenceError(persistErr)
					return false
				}
				return c.finalizeActiveBatch(batchIDs)
			}
		}

		if errors.Is(err, tgtransport.ErrAlbumRejected) {
			for _, id := range batchIDs {
				delete(restaged, id)
				delete(stagedMetrics, id)
			}
			return c.failAlbumBatchAndContinue(batchIDs, err)
		}

		c.mu.Lock()
		cancelAll = c.cancelAllRequested
		paused = c.paused || c.pauseRequested
		hasPending := c.hasAnyPendingLocked(batchIDs)
		c.mu.Unlock()

		if !cancelAll && !paused && !hasPending && ctx.Err() == nil && isRetryableUploadError(ctx, err) && retryIndex < len(c.uploadRetryDelays) {
			delay := c.uploadRetryDelays[retryIndex]
			_ = diagnostics.Logf(
				"album_retry_wait group=%s retry=%d max_retries=%d delay_ms=%d error_type=%T error=%q",
				groupID,
				retryIndex+1,
				len(c.uploadRetryDelays),
				delay.Milliseconds(),
				err,
				diagnostics.SummarizeError(err),
			)
			waitErr := c.waitBeforeAlbumRetry(ctx, batchIDs, err, delay, retryIndex+1)
			if waitErr == nil {
				continue
			}
			err = waitErr
		}

		if errors.Is(err, errQueuePersistenceLost) {
			c.clearPendingRemovalsForIDs(batchIDs)
			_ = c.failAlbumBatchAndContinue(batchIDs, err)
			return false
		}

		c.mu.Lock()
		cancelAll = c.cancelAllRequested
		paused = c.paused || c.pauseRequested
		hasPending = c.hasAnyPendingLocked(batchIDs)
		c.mu.Unlock()

		if cancelAll || ctx.Err() != nil || paused || errors.Is(err, errQueuePaused) {
			c.revertBatchBeforeSubmit(batchIDs, cancelAll, paused || errors.Is(err, errQueuePaused), ctx.Err() != nil)
			return false
		}

		if hasPending {
			c.mu.Lock()
			for _, id := range batchIDs {
				if idx := findJobIndexLocked(c.jobs, id); idx >= 0 {
					c.jobs[idx].State = model.JobQueued
					c.jobs[idx].Error = ""
					c.jobs[idx].Note = ""
					c.jobs[idx].BytesPerSecond = 0
				}
			}
			c.queueRevision++
			c.notifyLocked()
			c.mu.Unlock()
			if persistErr := c.persist(); persistErr != nil {
				c.clearPendingRemovalsForIDs(batchIDs)
				c.finishActiveBatch()
				c.setPersistenceError(persistErr)
				return false
			}
			return c.finalizeActiveBatch(batchIDs)
		}

		if isRetryableUploadError(ctx, err) && len(c.uploadRetryDelays) > 0 && retryIndex >= len(c.uploadRetryDelays) {
			err = fmt.Errorf("自动重试 %d 次后仍失败：%w", len(c.uploadRetryDelays), err)
		}
		for _, id := range batchIDs {
			delete(restaged, id)
			delete(stagedMetrics, id)
		}
		return c.failAlbumBatchAndContinue(batchIDs, err)
	}
}

func (c *Controller) revertBatchBeforeSubmit(batchIDs []string, cancelAll, paused, ctxCancelled bool) {
	var firstName string
	c.mu.Lock()
	for _, id := range batchIDs {
		idx := findJobIndexLocked(c.jobs, id)
		if idx < 0 {
			continue
		}
		if firstName == "" {
			firstName = c.jobs[idx].Name
		}
		c.jobs[idx].Note = ""
		c.jobs[idx].BytesPerSecond = 0
		if c.jobs[idx].State == model.JobCancelled {
			continue
		}
		if c.jobs[idx].State == model.JobCancelled {
			continue
		}
		switch {
		case cancelAll:
			c.jobs[idx].State = model.JobCancelled
			c.jobs[idx].Error = ""
			c.jobs[idx].Staged = nil
			c.jobs[idx].Uploaded = 0
		case ctxCancelled:
			c.jobs[idx].State = model.JobInterrupted
			if paused {
				c.jobs[idx].Error = "队列已暂停，可重新开始当前任务"
			} else {
				c.jobs[idx].Error = "程序关闭或连接中断，可重新开始上传"
			}
		default:
			c.jobs[idx].State = model.JobQueued
			c.jobs[idx].Error = ""
		}
	}
	c.queueRevision++
	c.notifyLocked()
	c.mu.Unlock()
	if cancelAll || ctxCancelled {
		summary := fmt.Sprintf("合并消息（%d 个文件）已暂停/中断", len(batchIDs))
		if cancelAll {
			summary = fmt.Sprintf("合并消息（%d 个文件）已取消", len(batchIDs))
		}
		c.emitLog(model.LogEntry{
			TimeMs:  time.Now().UnixMilli(),
			Kind:    "warn",
			Name:    firstName,
			Summary: summary,
		})
	}
	if persistErr := c.persist(); persistErr != nil {
		c.clearPendingRemovalsForIDs(batchIDs)
		c.finishActiveBatch()
		c.setPersistenceError(persistErr)
		return
	}
	_ = c.finalizeActiveBatch(batchIDs)
}

func (c *Controller) waitBeforeAlbumRetry(
	ctx context.Context,
	batchIDs []string,
	sendErr error,
	delay time.Duration,
	retryNumber int,
) error {
	retryMessage := fmt.Sprintf(
		"连接中断，%s 后自动重试（%d/%d）：%v",
		formatRetryDelay(delay),
		retryNumber,
		len(c.uploadRetryDelays),
		sendErr,
	)
	waitCtx, waitCancel := context.WithCancel(ctx)
	defer waitCancel()

	c.mu.Lock()
	if c.paused || c.pauseRequested {
		c.mu.Unlock()
		return errQueuePaused
	}
	if c.cancelAllRequested {
		c.mu.Unlock()
		return context.Canceled
	}
	for _, id := range batchIDs {
		if idx := findJobIndexLocked(c.jobs, id); idx >= 0 {
			c.jobs[idx].State = model.JobQueued
			c.jobs[idx].Note = ""
			c.jobs[idx].BytesPerSecond = 0
			c.jobs[idx].Error = retryMessage
		}
	}
	c.activeCancel = waitCancel
	c.retryWaitActive = true
	c.queueRevision++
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
	waitErr := wait(waitCtx, delay)
	c.mu.Lock()
	c.retryWaitActive = false
	c.activeCancel = nil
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

func (c *Controller) failAlbumBatchAndContinue(batchIDs []string, err error) bool {
	var firstName string
	wasCancelAll := false
	c.mu.Lock()
	wasCancelAll = c.cancelAllRequested
	for _, id := range batchIDs {
		idx := findJobIndexLocked(c.jobs, id)
		if idx < 0 {
			continue
		}
		if firstName == "" {
			firstName = c.jobs[idx].Name
		}
		cancelled := c.jobs[idx].State == model.JobCancelled || c.cancelAllRequested
		if cancelled {
			c.jobs[idx].State = model.JobCancelled
			c.jobs[idx].Error = ""
		} else {
			c.jobs[idx].State = model.JobFailed
			c.jobs[idx].Error = err.Error()
		}
		c.jobs[idx].Note = ""
		c.jobs[idx].Staged = nil
		c.jobs[idx].Uploaded = 0
		c.jobs[idx].BytesPerSecond = 0
	}
	if !c.cancelAllRequested {
		c.lastError = err.Error()
	} else {
		c.lastError = ""
	}
	c.queueRevision++
	c.notifyLocked()
	c.mu.Unlock()
	if wasCancelAll {
		c.emitLog(model.LogEntry{
			TimeMs:  time.Now().UnixMilli(),
			Kind:    "warn",
			Name:    firstName,
			Summary: fmt.Sprintf("合并消息（%d 个文件）已取消", len(batchIDs)),
		})
	} else {
		c.emitLog(model.LogEntry{
			TimeMs:  time.Now().UnixMilli(),
			Kind:    "error",
			Name:    firstName,
			Summary: fmt.Sprintf("合并发送失败（%d 个文件）：%v", len(batchIDs), err),
		})
	}
	if persistErr := c.persist(); persistErr != nil {
		c.clearPendingRemovalsForIDs(batchIDs)
		c.finishActiveBatch()
		c.setPersistenceError(persistErr)
		return false
	}
	return c.finalizeActiveBatch(batchIDs)
}

func (c *Controller) finalizeActiveBatch(batchIDs []string) bool {
	for {
		if !c.finishActiveBatchUnlessPending(batchIDs) {
			return true
		}
		if removeErr := c.removeBatchAfterTerminalPersist(batchIDs); removeErr != nil {
			c.setPersistenceError(removeErr)
			c.finishActiveBatch()
			return false
		}
	}
}

func (c *Controller) finishActiveBatchUnlessPending(ids []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		if _, pending := c.pendingRemoval[id]; pending {
			return true
		}
	}
	c.clearActiveBatchLocked()
	c.notifyLocked()
	return false
}

func (c *Controller) finishActiveBatch() {
	c.mu.Lock()
	c.clearActiveBatchLocked()
	c.notifyLocked()
	c.mu.Unlock()
}

func (c *Controller) clearActiveBatchLocked() {
	c.activeID = ""
	c.activeBatch = nil
	c.activeCancel = nil
	c.activeAttempt = 0
	c.retryWaitActive = false
}

func (c *Controller) clearPendingRemovalsForIDs(ids []string) {
	c.mu.Lock()
	changed := false
	for _, id := range ids {
		if _, ok := c.pendingRemoval[id]; ok {
			delete(c.pendingRemoval, id)
			changed = true
		}
	}
	if changed {
		c.notifyLocked()
	}
	c.mu.Unlock()
}

func (c *Controller) hasAnyPendingLocked(ids []string) bool {
	for _, id := range ids {
		if _, ok := c.pendingRemoval[id]; ok {
			return true
		}
	}
	return false
}

func (c *Controller) cancelAllRequestedLocked() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cancelAllRequested
}

func (c *Controller) removeBatchAfterTerminalPersist(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	idSet := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id != "" {
			idSet[id] = struct{}{}
		}
	}
	for {
		c.mu.RLock()
		toRemove := make(map[string]struct{}, len(idSet))
		for id := range idSet {
			if _, pending := c.pendingRemoval[id]; pending {
				toRemove[id] = struct{}{}
			}
		}
		if len(toRemove) == 0 {
			c.mu.RUnlock()
			return nil
		}
		current := cloneJobsForPersistence(c.jobs)
		revision := c.queueRevision
		channel := c.channel
		paused := c.paused
		folder := c.folder
		protected := c.activeIDSetLocked()
		for pid := range c.pendingRemoval {
			if _, removing := toRemove[pid]; !removing {
				protected[pid] = struct{}{}
			}
		}
		c.mu.RUnlock()

		remaining, removed := filteredJobs(current, func(job model.Job) bool {
			_, ok := toRemove[job.ID]
			return ok
		})
		if removed == 0 {
			c.clearPendingRemovalsForIDs(ids)
			return nil
		}
		cleanupSingleMemberEditableGroups(remaining, protected)
		if err := c.persistCandidate(remaining, channel, paused, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.clearPendingRemovalsForIDs(ids)
			return err
		}
		c.mu.Lock()
		if c.queueRevision != revision {
			c.mu.Unlock()
			continue
		}
		c.preserveActiveProgressLocked(remaining)
		c.jobs = cloneJobsForPersistence(remaining)
		for id := range toRemove {
			delete(c.pendingRemoval, id)
		}
		c.folder = folderIfJobs(c.jobs, folder)
		c.queueRevision++
		c.lastError = ""
		c.notifyLocked()
		c.mu.Unlock()
		return nil
	}
}
