package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/diagnostics"
	"github.com/Jaaayden/telegram-uploader/internal/media"
	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

func (c *Controller) Start(parent context.Context) error {
	if !c.opMu.TryLock() {
		return errors.New("另一个队列操作正在准备，请稍后重试")
	}
	defer c.opMu.Unlock()
	c.mu.Lock()
	if c.running || c.runDone != nil {
		c.mu.Unlock()
		return errors.New("上传队列正在运行或完成清理")
	}
	if c.gateway == nil {
		c.mu.Unlock()
		return errors.New("请先连接 Telegram Bot")
	}
	if c.channel.ID == 0 {
		c.mu.Unlock()
		return errors.New("请先绑定目标频道")
	}
	if !hasRunnableJob(c.jobs) {
		c.mu.Unlock()
		return errors.New("队列中没有待上传文件")
	}
	wasPaused := c.paused || c.pauseRequested
	if wasPaused {
		c.paused = false
		c.pauseRequested = false
		c.pauseRevision++
		c.queueRevision++
	}
	startPauseRevision := c.pauseRevision
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	runDone := make(chan struct{})
	c.running = true
	c.allCancel = cancel
	c.runDone = runDone
	c.cancelJobID = ""
	c.cancelAllRequested = false
	c.lastError = ""
	c.notifyLocked()
	c.mu.Unlock()

	// Persist every random_id before the first send can happen.
	if err := c.persist(); err != nil {
		cancel()
		c.mu.Lock()
		c.running = false
		c.allCancel = nil
		c.runDone = nil
		if wasPaused && c.pauseRevision == startPauseRevision {
			c.paused = true
			c.pauseRevision++
			c.queueRevision++
		}
		// A pause request is transient and only meaningful while Running is
		// true. Preserve any newer paused intent, but normalize its view.
		c.pauseRequested = false
		c.lastError = err.Error()
		c.notifyLocked()
		close(runDone)
		c.mu.Unlock()
		return fmt.Errorf("保存上传队列失败：%w", err)
	}
	_ = diagnostics.Logf("queue_start jobs=%d", len(c.Snapshot().Jobs))
	go c.runQueue(ctx, cancel)
	return nil
}

func hasRunnableJob(jobs []model.Job) bool {
	for _, job := range jobs {
		if job.State == model.JobQueued || job.State == model.JobInterrupted {
			return true
		}
	}
	return false
}

type preparedJobInput struct {
	file       *os.File
	metadata   model.VideoMetadata
	imageMeta  model.ImageMetadata
	uploadName string
	uploadSize int64
	tempPath   string
}

func (p *preparedJobInput) cleanup() {
	if p == nil {
		return
	}
	if p.file != nil {
		_ = p.file.Close()
		p.file = nil
	}
	if p.tempPath != "" {
		_ = os.Remove(p.tempPath)
		p.tempPath = ""
	}
}

func isSmallUpload(job model.Job) bool {
	if job.EffectiveMediaKind() == model.MediaImage && job.EffectiveImageSendMode() == model.ImageSendPhoto {
		return true
	}
	return job.Size <= tgtransport.BigFileThreshold
}

func scaleProgressToJob(progress model.Progress, uploadSize, jobSize int64) model.Progress {
	if uploadSize > 0 && jobSize > 0 && uploadSize != jobSize {
		scaled := min(jobSize, progress.BytesDone*jobSize/uploadSize)
		if progress.BytesTotal > 0 && progress.BytesDone >= progress.BytesTotal {
			scaled = jobSize
		}
		progress.BytesDone = scaled
		progress.BytesTotal = jobSize
	}
	return progress
}

func openVerifiedJob(ctx context.Context, job model.Job) (*preparedJobInput, error) {
	pathInfo, err := os.Lstat(job.Path)
	if err != nil {
		return nil, fmt.Errorf("上传前检查失败：%w", err)
	}
	if !pathInfo.Mode().IsRegular() || pathInfo.Size() != job.Size || !pathInfo.ModTime().Equal(job.ModTime) {
		return nil, errors.New("上传前检查失败：文件已被替换或修改")
	}
	file, err := os.Open(job.Path)
	if err != nil {
		return nil, fmt.Errorf("打开文件失败：%w", err)
	}
	fileInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("读取文件状态失败：%w", err)
	}
	if !fileInfo.Mode().IsRegular() || !os.SameFile(pathInfo, fileInfo) || fileInfo.Size() != job.Size || !fileInfo.ModTime().Equal(job.ModTime) {
		_ = file.Close()
		return nil, errors.New("上传前检查失败：文件在扫描后发生了变化")
	}

	if job.EffectiveMediaKind() == model.MediaImage {
		if job.EffectiveImageSendMode() == model.ImageSendDocument {
			if fileInfo.Size() <= 0 {
				_ = file.Close()
				return nil, errors.New("上传前检查失败：文件为空")
			}
			// Original document uploads do not depend on local image decoding:
			// best-effort inspect metadata for ImageSize attributes, falling
			// back to extension MIME for huge/unsupported/HEIC files.
			imgMeta, inspectErr := media.InspectImageFile(file, job.Path)
			if inspectErr != nil {
				if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
					_ = file.Close()
					return nil, fmt.Errorf("重置文件读取位置失败：%w", seekErr)
				}
				imgMeta = model.ImageMetadata{MIME: media.ImageMIME(filepath.Ext(job.Path))}
			}
			return &preparedJobInput{
				file:       file,
				imageMeta:  imgMeta,
				uploadName: job.Name,
				uploadSize: job.Size,
			}, nil
		}
		imgMeta, err := media.InspectImageFile(file, job.Path)
		if err != nil {
			_ = file.Close()
			return nil, err
		}
		if !imgMeta.NeedsConvert {
			uploadName := job.Name
			if imgMeta.Format == "jpeg" {
				extLower := strings.ToLower(strings.TrimPrefix(filepath.Ext(job.Name), "."))
				if extLower != "jpg" && extLower != "jpeg" {
					uploadName = media.ConvertedPhotoName(job.Name)
				}
			}
			return &preparedJobInput{
				file:       file,
				imageMeta:  imgMeta,
				uploadName: uploadName,
				uploadSize: job.Size,
			}, nil
		}
		_ = file.Close()
		if imgMeta.ConvertUnsupported {
			if imgMeta.PhotoIssue != "" {
				return nil, errors.New(imgMeta.PhotoIssue)
			}
			return nil, errors.New("该图片无法转换为 Telegram 相册图，请改以原图文件发送")
		}
		tmpPath, outSize, outW, outH, convErr := media.ConvertForTelegramPhoto(ctx, job.Path, imgMeta)
		if convErr != nil {
			return nil, convErr
		}
		tmpFile, openErr := os.Open(tmpPath)
		if openErr != nil {
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("打开转换后的临时图片失败：%w", openErr)
		}
		imgMeta.Width = outW
		imgMeta.Height = outH
		imgMeta.Format = "jpeg"
		imgMeta.MIME = "image/jpeg"
		imgMeta.Orientation = 1
		imgMeta.NeedsConvert = false
		return &preparedJobInput{
			file:       tmpFile,
			imageMeta:  imgMeta,
			uploadName: media.ConvertedPhotoName(job.Name),
			uploadSize: outSize,
			tempPath:   tmpPath,
		}, nil
	}

	metadata, err := media.ParseMP4MetadataFile(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &preparedJobInput{
		file:       file,
		metadata:   metadata,
		uploadName: job.Name,
		uploadSize: job.Size,
	}, nil
}

func (c *Controller) runQueue(ctx context.Context, cancel context.CancelFunc) {
	c.mu.RLock()
	runDone := c.runDone
	c.mu.RUnlock()
	var stats uploadStats
	var stagedMetricsMu sync.Mutex
	stagedMetrics := make(map[string]stagedTransfer)
	restaged := make(map[string]bool)
	var lookahead *preuploadHandle
	runBegan := time.Now()
	defer func() {
		if lookahead != nil {
			lookahead.abort()
			lookahead = nil
		}
		c.mu.Lock()
		c.running = false
		if c.pauseRequested {
			c.pauseRevision++
		}
		c.pauseRequested = false
		c.activeID = ""
		c.activeBatch = nil
		c.activeCancel = nil
		c.activeAttempt = 0
		c.retryWaitActive = false
		clear(c.activeJobs)
		clear(c.cancelledJobs)
		clear(c.pendingRemoval)
		clear(c.lookaheads)
		c.allCancel = nil
		c.cancelJobID = ""
		c.cancelAllRequested = false
		c.notifyLocked()
		c.mu.Unlock()
		if err := c.persist(); err != nil {
			c.setPersistenceError(err)
		}
		cancel()
		stopped := time.Now()
		avgQueueSpeed := transferRate(stats.bytes, stats.elapsed)
		_ = diagnostics.Logf(
			"queue_stop finished_at=%q run_elapsed=%s sent=%d sent_bytes=%d upload_time=%s avg_speed=%s",
			formatLocalTime(stopped),
			formatElapsed(stopped.Sub(runBegan)),
			stats.jobs,
			stats.bytes,
			formatElapsed(stats.elapsed),
			formatRate(avgQueueSpeed),
		)
		if stats.jobs > 0 {
			c.emitLog(model.LogEntry{
				TimeMs:    stopped.UnixMilli(),
				Kind:      "summary",
				SentBytes: stats.bytes,
				ElapsedMs: stats.elapsed.Milliseconds(),
				AvgSpeed:  avgQueueSpeed,
				Summary: fmt.Sprintf(
					"本轮上传结束：共 %d 个文件（%s），上传耗时 %s，平均速度 %s",
					stats.jobs,
					formatBytesCompact(stats.bytes),
					formatElapsed(stats.elapsed),
					formatRate(avgQueueSpeed),
				),
			})
		}
		if runDone != nil {
			c.mu.Lock()
			close(runDone)
			if c.runDone == runDone {
				c.runDone = nil
			}
			c.mu.Unlock()
		}
	}()

	for {
		_, supportsAlbum := c.currentGateway().(tgtransport.AlbumGateway)
		work := c.nextWork(supportsAlbum)
		switch work.kind {
		case workNone:
			return
		case workSendAlbum:
			if lookahead != nil {
				lookahead.abort()
				lookahead = nil
			}
			if !c.runSendAlbum(ctx, work.groupID, work.channel, &stats, stagedMetrics, restaged) {
				return
			}
			continue
		case workStageAlbumBatch:
			if lookahead != nil {
				lookahead.abort()
				lookahead = nil
			}
			if !c.runStageAlbumBatch(ctx, work.groupID, work.batch, work.channel, work.concurrency, stagedMetrics, &stagedMetricsMu) {
				return
			}
			continue
		case workStageAlbumMember:
			if lookahead != nil {
				lookahead.abort()
				lookahead = nil
			}
		}
		if err := ctx.Err(); err != nil {
			return
		}
		job, channel, stage := work.job, work.channel, work.kind == workStageAlbumMember

		if !stage && lookahead != nil && !lookahead.matches(job, channel) {
			lookahead.abort()
			lookahead = nil
		}

		var nextLookaheadMu sync.Mutex
		var nextLookahead *preuploadHandle
		var maybeStartNext func()
		if !stage {
			if preGateway, canPreupload := c.currentGateway().(tgtransport.PreuploadGateway); canPreupload {
				if nextJob, nextCh, hasNext := c.peekNextSingle(job.ID); hasNext {
					maybeStartNext = func() {
						if ctx.Err() != nil || c.queuePaused() || c.cancelAllRequestedLocked() {
							return
						}
						nextLookaheadMu.Lock()
						defer nextLookaheadMu.Unlock()
						if nextLookahead != nil {
							return
						}
						nextLookahead = c.startLookahead(ctx, nextJob, nextCh, preGateway)
					}
					if isSmallUpload(job) && isSmallUpload(nextJob) {
						maybeStartNext()
					}
				}
			}
		}

		jobCtx, jobCancel := context.WithCancel(ctx)
		// Bytes a previous attempt already got to Telegram are not sent again,
		// so they do not count towards this run's speed.
		var resumedBytes int64
		if token := resumeToken(&job); token.Usable(job.Size) {
			resumedBytes = token.ResumedBytes()
		}
		_ = diagnostics.Logf(
			"job_start id=%s name=%q position=%d size=%d resumed_bytes=%d started_at=%q",
			job.ID, job.Name, job.Position, job.Size, resumedBytes, formatLocalTime(time.Now()),
		)
		jobBegan := time.Now()
		var (
			messageID          int
			staged             model.StagedMedia
			actualUploadSize   int64
			err                error
			overrideJobElapsed time.Duration
		)
		if stage {
			staged, actualUploadSize, err = c.stageJobWithRetry(jobCtx, job, channel, jobCancel)
		} else {
			usedLookahead := false
			if lookahead != nil {
				currentLookahead := lookahead
				lookahead = nil
				if preGateway, canPreupload := c.currentGateway().(tgtransport.PreuploadGateway); canPreupload {
					messageID, actualUploadSize, overrideJobElapsed, usedLookahead, err = c.commitLookaheadJob(
						jobCtx, job, channel, jobCancel, currentLookahead, preGateway, maybeStartNext,
					)
				} else {
					currentLookahead.abort()
				}
			}
			if !usedLookahead && err == nil {
				messageID, actualUploadSize, err = c.uploadJobWithRetryHook(jobCtx, job, channel, jobCancel, maybeStartNext)
			}
		}
		jobElapsed := time.Since(jobBegan)
		if overrideJobElapsed > 0 {
			jobElapsed = overrideJobElapsed
		}
		jobContextCancelled := jobCtx.Err() != nil

		c.mu.Lock()
		c.activeCancel = nil
		c.activeAttempt = 0
		c.retryWaitActive = false
		cancelCurrent := c.cancelJobID == job.ID
		if cancelCurrent {
			c.cancelJobID = ""
		}
		cancelAll := c.cancelAllRequested
		c.mu.Unlock()
		jobCancel()

		nextLookaheadMu.Lock()
		startedNext := nextLookahead
		nextLookahead = nil
		nextLookaheadMu.Unlock()

		if err != nil {
			keepRunning := c.handleTransferAttemptError(ctx, job, jobElapsed, err, cancelCurrent, cancelAll, jobContextCancelled)
			if !keepRunning {
				if startedNext != nil {
					startedNext.abort()
				}
				return
			}
			if startedNext != nil && !c.queuePaused() && ctx.Err() == nil {
				lookahead = startedNext
			} else if startedNext != nil {
				startedNext.abort()
			}
			continue
		}

		if startedNext != nil && !c.queuePaused() && ctx.Err() == nil {
			lookahead = startedNext
		} else if startedNext != nil {
			startedNext.abort()
		}

		if actualUploadSize <= 0 {
			actualUploadSize = job.Size
		}
		sentBytes := max(actualUploadSize-resumedBytes, 0)
		if stage {
			stagedMetricsMu.Lock()
			stagedMetrics[job.ID] = stagedTransfer{bytes: sentBytes, elapsed: jobElapsed}
			stagedMetricsMu.Unlock()
			_ = diagnostics.Logf(
				"job_staged id=%s name=%q size=%d sent_bytes=%d elapsed=%s",
				job.ID, job.Name, job.Size, sentBytes, formatElapsed(jobElapsed),
			)
			c.mu.Lock()
			current := findJobIndexLocked(c.jobs, job.ID)
			if current < 0 {
				c.mu.Unlock()
				continue
			}
			c.jobs[current].State = model.JobQueued
			c.jobs[current].Uploaded = c.jobs[current].Size
			c.jobs[current].BytesPerSecond = 0
			c.jobs[current].Staged = cloneStagedMedia(&staged)
			c.jobs[current].Error = ""
			c.jobs[current].Note = ""
			clearResume(&c.jobs[current])
			c.queueRevision++
			c.notifyLocked()
			c.mu.Unlock()
			if err := c.persist(); err != nil {
				c.clearPendingRemoval(job.ID)
				c.setPersistenceError(err)
				return
			}
			if c.finishActiveJobUnlessPending(job.ID) {
				if removeErr := c.removeAfterTerminalPersist(job.ID); removeErr != nil {
					c.setPersistenceError(removeErr)
					c.finishActiveJob(job.ID)
					return
				}
				c.finishActiveJob(job.ID)
			}
			continue
		}

		completed := time.Now()
		avgSpeed := transferRate(sentBytes, jobElapsed)
		elapsedMs := jobElapsed.Milliseconds()
		stats.add(sentBytes, jobElapsed)
		_ = diagnostics.Logf(
			"job_sent id=%s name=%q message_id=%d size=%d sent_bytes=%d finished_at=%q elapsed=%s avg_speed=%s",
			job.ID,
			job.Name,
			messageID,
			job.Size,
			sentBytes,
			formatLocalTime(completed),
			formatElapsed(jobElapsed),
			formatRate(avgSpeed),
		)
		c.emitLog(model.LogEntry{
			TimeMs:    completed.UnixMilli(),
			Kind:      "sent",
			JobID:     job.ID,
			Name:      job.Name,
			Size:      job.Size,
			SentBytes: sentBytes,
			ElapsedMs: elapsedMs,
			AvgSpeed:  avgSpeed,
			Summary: fmt.Sprintf(
				"上传完成 · 耗时 %s · 均速 %s",
				formatElapsed(jobElapsed),
				formatRate(avgSpeed),
			),
		})
		c.mu.Lock()
		current := findJobIndexLocked(c.jobs, job.ID)
		if current < 0 {
			c.mu.Unlock()
			continue
		}
		c.jobs[current].State = model.JobSent
		c.jobs[current].Uploaded = c.jobs[current].Size
		c.jobs[current].MessageID = messageID
		c.jobs[current].ChannelID = channel.ID
		c.jobs[current].CompletedAt = &completed
		c.jobs[current].UploadElapsedMs = elapsedMs
		c.jobs[current].AvgSpeed = avgSpeed
		c.jobs[current].Error = ""
		c.jobs[current].Note = ""
		c.jobs[current].Staged = nil
		clearResume(&c.jobs[current])
		c.queueRevision++
		c.notifyLocked()
		c.mu.Unlock()
		if err := c.persist(); err != nil {
			c.clearPendingRemoval(job.ID)
			c.mu.Lock()
			c.lastError = "消息已发送，但保存本地状态失败：" + err.Error()
			c.notifyLocked()
			c.mu.Unlock()
			return
		}
		if c.finishActiveJobUnlessPending(job.ID) {
			if removeErr := c.removeAfterTerminalPersist(job.ID); removeErr != nil {
				c.setPersistenceError(removeErr)
				c.finishActiveJob(job.ID)
				return
			}
			c.finishActiveJob(job.ID)
		}
	}
}

func (c *Controller) handleTransferAttemptError(
	ctx context.Context,
	job model.Job,
	jobElapsed time.Duration,
	err error,
	cancelCurrent bool,
	cancelAll bool,
	jobContextCancelled bool,
) bool {
	rpcCode, rpcType := tgtransport.LogErrorFields(err)
	if rpcCode != 0 {
		_ = diagnostics.Logf(
			"job_attempt_end id=%s name=%q success=false elapsed=%s error_type=%T rpc_code=%d rpc_type=%q cancelled=%t outcome_unknown=%t error=%q",
			job.ID,
			job.Name,
			formatElapsed(jobElapsed),
			err,
			rpcCode,
			rpcType,
			errors.Is(err, context.Canceled),
			errors.Is(err, tgtransport.ErrSendOutcomeUnknown),
			diagnostics.SummarizeError(err),
		)
	} else {
		_ = diagnostics.Logf(
			"job_attempt_end id=%s name=%q success=false elapsed=%s error_type=%T cancelled=%t outcome_unknown=%t error=%q",
			job.ID,
			job.Name,
			formatElapsed(jobElapsed),
			err,
			errors.Is(err, context.Canceled),
			errors.Is(err, tgtransport.ErrSendOutcomeUnknown),
			diagnostics.SummarizeError(err),
		)
	}
	if errors.Is(err, errQueueJobCancelled) || errors.Is(err, errQueueJobNotRunnable) {
		c.finishActiveJob(job.ID)
		return true
	}
	if errors.Is(err, tgtransport.ErrSendOutcomeUnknown) {
		c.mu.Lock()
		if current := findJobIndexLocked(c.jobs, job.ID); current >= 0 {
			c.jobs[current].State = model.JobConfirming
			c.jobs[current].BytesPerSecond = 0
			c.jobs[current].Note = ""
			c.jobs[current].Error = "消息可能已经送达；请先检查频道，再选择“已发送”或“重试”"
			c.lastError = c.jobs[current].Error
		}
		// An unknown outcome must stay visible for manual confirmation;
		// never delete it merely because the user clicked Remove.
		delete(c.pendingRemoval, job.ID)
		c.queueRevision++
		c.notifyLocked()
		c.mu.Unlock()
		if persistErr := c.persist(); persistErr != nil {
			c.setPersistenceError(persistErr)
		}
		c.emitLog(model.LogEntry{
			TimeMs:    time.Now().UnixMilli(),
			Kind:      "warn",
			JobID:     job.ID,
			Name:      job.Name,
			Size:      job.Size,
			ElapsedMs: jobElapsed.Milliseconds(),
			Summary:   "提交结果不确定，请先检查频道（耗时 " + formatElapsed(jobElapsed) + "）",
		})
		return false
	}
	if errors.Is(err, errQueuePaused) {
		jobContextCancelled = true
	}
	if errors.Is(err, errQueuePersistenceLost) {
		c.clearPendingRemoval(job.ID)
		_ = c.failJob(job.ID, err)
		return false
	}
	if jobContextCancelled || cancelCurrent || cancelAll || ctx.Err() != nil {
		c.mu.Lock()
		current := findJobIndexLocked(c.jobs, job.ID)
		if current >= 0 {
			if cancelCurrent || cancelAll {
				c.jobs[current].State = model.JobCancelled
				c.jobs[current].Error = ""
			} else {
				c.jobs[current].State = model.JobInterrupted
				if c.paused || c.pauseRequested {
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
			c.finishActiveJob(job.ID)
			return false
		} else if c.finishActiveJobUnlessPending(job.ID) {
			if removeErr := c.removeAfterTerminalPersist(job.ID); removeErr != nil {
				c.setPersistenceError(removeErr)
			}
			c.finishActiveJob(job.ID)
		}
		warnText := "已暂停/中断（耗时 " + formatElapsed(jobElapsed) + "）"
		if cancelCurrent || cancelAll {
			warnText = "已取消（耗时 " + formatElapsed(jobElapsed) + "）"
		}
		c.emitLog(model.LogEntry{
			TimeMs:    time.Now().UnixMilli(),
			Kind:      "warn",
			JobID:     job.ID,
			Name:      job.Name,
			Size:      job.Size,
			ElapsedMs: jobElapsed.Milliseconds(),
			Summary:   warnText,
		})
		return ctx.Err() == nil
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
		c.finishActiveJob(job.ID)
		return false
	}
	if c.finishActiveJobUnlessPending(job.ID) {
		if removeErr := c.removeAfterTerminalPersist(job.ID); removeErr != nil {
			c.setPersistenceError(removeErr)
			c.finishActiveJob(job.ID)
			return false
		}
		c.finishActiveJob(job.ID)
	}
	return true
}

// finishActiveJobUnlessPending atomically closes an active job only when a
// concurrent removal request has not arrived. If it returns true, the caller
// keeps the active identity until removeAfterTerminalPersist finishes.
func (c *Controller) finishActiveJobUnlessPending(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeID != id {
		return false
	}
	if _, pending := c.pendingRemoval[id]; pending {
		return true
	}
	c.clearActiveJobLocked(id)
	c.notifyLocked()
	return false
}

func (c *Controller) finishActiveJob(id string) {
	c.mu.Lock()
	if c.activeID == id {
		c.clearActiveJobLocked(id)
		c.notifyLocked()
	}
	c.mu.Unlock()
}

func (c *Controller) clearActiveJobLocked(id string) {
	c.activeID = ""
	c.activeBatch = nil
	c.activeCancel = nil
	c.activeAttempt = 0
	c.retryWaitActive = false
	if c.cancelJobID == id {
		c.cancelJobID = ""
	}
}

func (c *Controller) clearPendingRemoval(id string) {
	c.mu.Lock()
	if _, ok := c.pendingRemoval[id]; ok {
		delete(c.pendingRemoval, id)
		c.notifyLocked()
	}
	c.mu.Unlock()
}

// removeAfterTerminalPersist performs the destructive local queue edit only
// after the terminal state (Sent, Cancelled, Interrupted, or Failed) has been durably saved. The
// filtered candidate is persisted before it is published, so a failed write
// leaves the terminal record visible and recoverable.
func (c *Controller) removeAfterTerminalPersist(id string) error {
	for {
		c.mu.RLock()
		current := cloneJobsForPersistence(c.jobs)
		revision := c.queueRevision
		channel := c.channel
		paused := c.paused
		folder := c.folder
		index := findJobIndexLocked(current, id)
		protected := c.activeIDSetLocked()
		for pid := range c.pendingRemoval {
			protected[pid] = struct{}{}
		}
		c.mu.RUnlock()
		if index < 0 {
			c.clearPendingRemoval(id)
			return nil
		}
		remaining, _ := filteredJobs(current, func(job model.Job) bool { return job.ID == id })
		cleanupSingleMemberEditableGroups(remaining, protected)
		if err := c.persistCandidate(remaining, channel, paused, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.clearPendingRemoval(id)
			return err
		}
		c.mu.Lock()
		if c.queueRevision != revision {
			c.mu.Unlock()
			continue
		}
		c.preserveActiveProgressLocked(remaining)
		c.jobs = cloneJobsForPersistence(remaining)
		delete(c.pendingRemoval, id)
		if len(c.jobs) == 0 {
			c.folder = ""
		} else {
			c.folder = folder
		}
		c.queueRevision++
		c.lastError = ""
		c.notifyLocked()
		c.mu.Unlock()
		return nil
	}
}

func (c *Controller) currentGateway() tgtransport.Gateway {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.gateway
}

type workKind uint8

const (
	workNone workKind = iota
	workUploadSingle
	workStageAlbumMember
	workStageAlbumBatch
	workSendAlbum
)

type queueWork struct {
	kind        workKind
	job         model.Job
	batch       []model.Job
	concurrency int
	channel     model.Channel
	groupID     string
}

func (c *Controller) nextWork(supportsAlbum bool) queueWork {
	c.mu.RLock()
	if c.paused || c.pauseRequested {
		c.mu.RUnlock()
		return queueWork{kind: workNone}
	}
	var first *model.Job
	for i := range c.jobs {
		if c.jobs[i].State == model.JobQueued || c.jobs[i].State == model.JobInterrupted {
			first = &c.jobs[i]
			break
		}
	}
	if first == nil {
		c.mu.RUnlock()
		return queueWork{kind: workNone}
	}
	if first.GroupID == "" || !supportsAlbum {
		work := queueWork{
			kind:    workUploadSingle,
			job:     *first,
			channel: c.channel,
		}
		c.mu.RUnlock()
		return work
	}
	members := collectRunnableGroupLocked(c.jobs, first.GroupID)
	channel := c.channel
	groupID := first.GroupID
	gateway := c.gateway
	c.mu.RUnlock()
	if len(members) == 0 {
		return queueWork{kind: workNone}
	}
	if len(members) == 1 && members[0].Staged == nil {
		return queueWork{
			kind:    workUploadSingle,
			job:     members[0],
			channel: channel,
		}
	}
	firstUnstaged := -1
	for i, member := range members {
		if member.Staged == nil {
			firstUnstaged = i
			break
		}
	}
	if firstUnstaged < 0 {
		return queueWork{
			kind:    workSendAlbum,
			channel: channel,
			groupID: groupID,
		}
	}
	if cg, ok := gateway.(tgtransport.ConcurrentStageGateway); ok {
		if maxConc := cg.MaxConcurrentSmallStages(); maxConc > 1 && isSmallUpload(members[firstUnstaged]) {
			var batch []model.Job
			for _, member := range members[firstUnstaged:] {
				if member.Staged != nil {
					continue
				}
				if !isSmallUpload(member) {
					break
				}
				batch = append(batch, member)
			}
			if len(batch) >= 2 {
				return queueWork{
					kind:        workStageAlbumBatch,
					batch:       batch,
					concurrency: maxConc,
					channel:     channel,
					groupID:     groupID,
				}
			}
		}
	}
	return queueWork{
		kind:    workStageAlbumMember,
		job:     members[firstUnstaged],
		channel: channel,
		groupID: groupID,
	}
}

func captionFromFilename(name string) string {
	return media.StripMediaExtension(name)
}

func (c *Controller) applyProgress(jobID string, progress model.Progress) {
	c.applyProgressForAttempt(jobID, 0, progress)
}

func (c *Controller) applyProgressForAttempt(jobID string, attemptID uint64, progress model.Progress) {
	c.mu.Lock()
	currentIndex := findJobIndexLocked(c.jobs, jobID)
	if currentIndex < 0 {
		c.mu.Unlock()
		return
	}
	if !c.isActiveAttemptLocked(jobID, attemptID) {
		c.mu.Unlock()
		return
	}
	job := &c.jobs[currentIndex]
	if job.State != model.JobUploading && job.State != model.JobSending {
		c.mu.Unlock()
		return
	}
	// Several gotd part workers can finish almost simultaneously. A callback
	// that was prepared first may acquire the controller after a newer one; do
	// not let it overwrite newer byte or speed information.
	if progress.BytesDone < job.Uploaded {
		c.mu.Unlock()
		return
	}
	job.Uploaded = progress.BytesDone
	job.BytesPerSecond = progress.BytesPerSecond
	c.notifyProgressLocked(ProgressUpdate{
		JobID:          jobID,
		AttemptID:      attemptID,
		Uploaded:       job.Uploaded,
		BytesPerSecond: job.BytesPerSecond,
	})
	c.mu.Unlock()
}

// applyCheckpoint records how far a big upload got, in memory only: it is
// written to disk with the next state change (pause, cancel, failure, exit),
// never once per part. The zero token means Telegram dropped the parts.
func (c *Controller) applyCheckpoint(jobID string, attemptID uint64, token tgtransport.ResumeToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isActiveAttemptLocked(jobID, attemptID) {
		return
	}
	index := findJobIndexLocked(c.jobs, jobID)
	if index < 0 {
		return
	}
	job := &c.jobs[index]
	if token.FileID == 0 {
		clearResume(job)
		return
	}
	at := token.At
	job.UploadFileID = token.FileID
	job.UploadParts = token.Parts
	job.UploadPartSize = token.PartSize
	job.UploadPartsAt = &at
}

// applyRepairProgress shows that parts Telegram had dropped are being sent
// again. It runs once per part, but only notifies when the whole percentage
// changes: at most a hundred snapshots for one repair.
func (c *Controller) applyRepairProgress(jobID string, attemptID uint64, done, total int64) {
	if total <= 0 {
		return
	}
	note := fmt.Sprintf("Telegram 清理了之前上传的部分，正在补传 %d%%", min(done*100/total, 100))
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isActiveAttemptLocked(jobID, attemptID) {
		return
	}
	index := findJobIndexLocked(c.jobs, jobID)
	if index < 0 || c.jobs[index].Note == note {
		return
	}
	c.jobs[index].Note = note
	c.notifyLocked()
}

func (c *Controller) prepareSendForAttempt(jobID string, attemptID uint64) error {
	c.mu.Lock()
	currentIndex := findJobIndexLocked(c.jobs, jobID)
	if currentIndex < 0 {
		c.mu.Unlock()
		return errors.New("消息提交前上传队列发生了变化")
	}
	if !c.isActiveAttemptLocked(jobID, attemptID) {
		c.mu.Unlock()
		return errors.New("消息提交前上传任务已失效")
	}
	job := &c.jobs[currentIndex]
	if job.State != model.JobUploading && job.State != model.JobSending {
		state := job.State
		c.mu.Unlock()
		return fmt.Errorf("消息提交前任务状态已变为 %s", state)
	}
	if job.State == model.JobSending {
		c.mu.Unlock()
		return nil
	}
	if c.interruptAttempt == attemptID {
		// PauseNow stopped this attempt; do not submit a message for it.
		c.mu.Unlock()
		return errQueuePaused
	}
	job.State = model.JobSending
	job.Uploaded = job.Size
	job.BytesPerSecond = 0
	c.queueRevision++
	c.notifyLocked()
	c.mu.Unlock()

	// Intermediate byte counters and resume checkpoints stay in memory. This
	// one transition is different: it is the durable boundary that
	// makes a crash during messages.sendMedia recover as Confirming rather than
	// blindly retrying a possibly delivered message.
	if err := c.persist(); err != nil {
		c.setPersistenceError(err)
		return fmt.Errorf("%w：保存消息提交状态失败：%v", errQueuePersistenceLost, err)
	}
	return nil
}

func (c *Controller) failJob(jobID string, err error) error {
	c.mu.Lock()
	if currentIndex := findJobIndexLocked(c.jobs, jobID); currentIndex >= 0 {
		cancelled := c.jobs[currentIndex].State == model.JobCancelled ||
			c.cancelAllRequested || c.cancelJobID == jobID
		if cancelled {
			// A cancellation can be durably committed after runQueue captured its
			// earlier flags but before this stale failure path acquires c.mu. Never
			// let that older error overwrite the user's newer cancellation.
			c.jobs[currentIndex].State = model.JobCancelled
			c.jobs[currentIndex].Error = ""
			c.lastError = ""
		} else {
			c.jobs[currentIndex].State = model.JobFailed
			c.jobs[currentIndex].Error = err.Error()
			c.lastError = err.Error()
		}
		c.jobs[currentIndex].BytesPerSecond = 0
		c.jobs[currentIndex].Note = ""
		c.queueRevision++
	} else {
		c.lastError = err.Error()
	}
	c.notifyLocked()
	c.mu.Unlock()
	if persistErr := c.persist(); persistErr != nil {
		c.setPersistenceError(persistErr)
		return persistErr
	}
	return nil
}
