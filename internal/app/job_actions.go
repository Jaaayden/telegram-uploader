package app

import (
	"context"
	"errors"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/model"
)

func hasLockedGroupSibling(jobs []model.Job, groupID, excludeID string, activeSet, pendingRemoval map[string]struct{}) bool {
	if groupID == "" {
		return false
	}
	for i := range jobs {
		j := jobs[i]
		if j.ID == excludeID || j.GroupID != groupID {
			continue
		}
		if _, active := activeSet[j.ID]; active {
			return true
		}
		if _, pending := pendingRemoval[j.ID]; pending {
			return true
		}
		if isPinnedState(j.State) {
			return true
		}
	}
	return false
}

func (c *Controller) CancelJob(id string) error {
	if id == "" {
		return errors.New("任务 ID 不能为空")
	}
	var cancel context.CancelFunc
	c.mu.Lock()
	index := findJobIndexLocked(c.jobs, id)
	if index < 0 {
		c.mu.Unlock()
		return errors.New("没有找到上传任务")
	}
	if _, pending := c.pendingRemoval[id]; pending {
		c.mu.Unlock()
		return errors.New("该任务正在取消并删除")
	}
	if st, ok := c.activeJobs[id]; ok {
		if c.jobs[index].State == model.JobUploading || (c.jobs[index].State == model.JobQueued && st.retryWait) {
			if st.cancel == nil {
				c.mu.Unlock()
				return errors.New("该任务当前无法取消")
			}
			c.cancelledJobs[id] = struct{}{}
			cancel = st.cancel
			c.notifyLocked()
			c.mu.Unlock()
			cancel()
			return nil
		}
		c.mu.Unlock()
		return errors.New("该任务正在合并提交中，不能单独取消")
	}
	if len(c.activeBatch) > 0 && c.isActiveLocked(id) {
		c.mu.Unlock()
		return errors.New("该任务正在合并提交中，不能单独取消")
	}
	if (c.jobs[index].State == model.JobUploading || c.jobs[index].State == model.JobSending) && c.activeID == id {
		if c.activeCancel == nil {
			c.mu.Unlock()
			return errors.New("该任务当前无法取消")
		}
		c.cancelJobID = id
		cancel = c.activeCancel
		c.notifyLocked()
		c.mu.Unlock()
		cancel()
		return nil
	}
	switch c.jobs[index].State {
	case model.JobQueued, model.JobInterrupted, model.JobFailed, model.JobSkipped:
		c.mu.Unlock()
	default:
		c.mu.Unlock()
		return errors.New("该任务已经结束或等待人工确认")
	}

	if !c.opMu.TryLock() {
		return errors.New("扫描或移动操作正在进行，请稍后重试")
	}
	defer c.opMu.Unlock()
	c.cancelLookaheadForJobs(map[string]struct{}{id: {}})
	for {
		c.mu.RLock()
		nextJobs := cloneJobsForPersistence(c.jobs)
		revision := c.queueRevision
		channel := c.channel
		paused := c.paused
		folder := c.folder
		activeSet := c.activeIDSetLocked()
		pendingRemoval := make(map[string]struct{}, len(c.pendingRemoval))
		for pid := range c.pendingRemoval {
			pendingRemoval[pid] = struct{}{}
		}
		c.mu.RUnlock()

		idx := findJobIndexLocked(nextJobs, id)
		if idx < 0 {
			return errors.New("没有找到上传任务")
		}
		if _, pending := pendingRemoval[id]; pending {
			return errors.New("该任务正在取消并删除")
		}
		if _, active := activeSet[id]; active {
			return errors.New("该任务正在上传，请重新取消")
		}
		switch nextJobs[idx].State {
		case model.JobQueued, model.JobInterrupted, model.JobFailed, model.JobSkipped:
			nextJobs[idx].State = model.JobCancelled
			nextJobs[idx].Error = ""
			if nextJobs[idx].Staged != nil {
				nextJobs[idx].Staged = nil
				nextJobs[idx].Uploaded = 0
			}
		default:
			return errors.New("该任务已经结束或等待人工确认")
		}
		if err := c.persistCandidate(nextJobs, channel, paused, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.setPersistenceError(err)
			return err
		}
		if c.commitCandidate(nextJobs, folder, revision) {
			return nil
		}
	}
}

func (c *Controller) CancelAll() error {
	// If Start is still durably saving the queue (or the runner is between
	// jobs), there is no active Telegram request to protect. Cancel the queue
	// context immediately so the runner cannot begin a new file in the window
	// before the revision-safe cancellation save below completes.
	c.mu.RLock()
	var cancelBeforeActive context.CancelFunc
	if c.running && c.activeID == "" && len(c.activeBatch) == 0 {
		cancelBeforeActive = c.allCancel
	}
	c.mu.RUnlock()
	if cancelBeforeActive != nil {
		cancelBeforeActive()
	}

	for {
		c.mu.RLock()
		jobs := cloneJobsForPersistence(c.jobs)
		channel := c.channel
		folder := c.folder
		revision := c.queueRevision
		c.mu.RUnlock()

		for i := range jobs {
			switch jobs[i].State {
			case model.JobQueued, model.JobInterrupted, model.JobFailed, model.JobSkipped:
				jobs[i].State = model.JobCancelled
				jobs[i].Error = ""
				if jobs[i].Staged != nil {
					jobs[i].Staged = nil
					jobs[i].Uploaded = 0
				}
			}
		}

		// Save the non-active cancellation states before publishing them or
		// interrupting the current transfer. If durable storage is unavailable,
		// the caller gets an error and both memory and queue.json retain the
		// pre-cancellation state instead of disagreeing after a restart.
		if err := c.persistCandidate(jobs, channel, false, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.setPersistenceError(err)
			return err
		}

		var cancel context.CancelFunc
		var lookaheadCancels []context.CancelFunc
		c.mu.Lock()
		if c.queueRevision != revision {
			c.mu.Unlock()
			continue
		}
		c.preserveActiveProgressLocked(jobs)
		c.jobs = cloneJobsForPersistence(jobs)
		if folder != "" || len(jobs) == 0 {
			c.folder = folder
		}
		c.pauseRevision++
		c.paused = false
		c.pauseRequested = false
		c.cancelAllRequested = true
		cancel = c.allCancel
		lookaheadCancels = c.takeAllLookaheadCancelsLocked()
		clear(c.lookaheads)
		c.queueRevision++
		c.lastError = ""
		c.notifyLocked()
		c.mu.Unlock()
		for _, fn := range lookaheadCancels {
			fn()
		}
		if cancel != nil {
			cancel()
		}
		return nil
	}
}

func (c *Controller) Retry(id string) error {
	if !c.opMu.TryLock() {
		return errors.New("扫描或移动操作正在进行，请稍后重试")
	}
	defer c.opMu.Unlock()
	for {
		c.mu.RLock()
		nextJobs := cloneJobsForPersistence(c.jobs)
		revision := c.queueRevision
		channel := c.channel
		paused := c.paused
		folder := c.folder
		activeSet := c.activeIDSetLocked()
		pendingRemoval := make(map[string]struct{}, len(c.pendingRemoval))
		for pid := range c.pendingRemoval {
			pendingRemoval[pid] = struct{}{}
		}
		c.mu.RUnlock()

		index := findJobIndexLocked(nextJobs, id)
		if index < 0 {
			return errors.New("没有找到上传任务")
		}
		if _, pending := pendingRemoval[id]; pending {
			return errors.New("该任务正在取消并删除")
		}
		if _, active := activeSet[id]; active && (nextJobs[index].State == model.JobUploading || nextJobs[index].State == model.JobSending) {
			return errors.New("当前上传任务不能重试，请先取消")
		}
		switch nextJobs[index].State {
		case model.JobFailed, model.JobInterrupted, model.JobCancelled, model.JobSkipped, model.JobConfirming:
			resetPendingJobProgress(&nextJobs[index])
			nextJobs[index].State = model.JobQueued
			if hasLockedGroupSibling(nextJobs, nextJobs[index].GroupID, nextJobs[index].ID, activeSet, pendingRemoval) {
				nextJobs[index].GroupID = ""
			}
			protected := make(map[string]struct{}, len(activeSet)+len(pendingRemoval))
			for pid := range activeSet {
				protected[pid] = struct{}{}
			}
			for pid := range pendingRemoval {
				protected[pid] = struct{}{}
			}
			cleanupSingleMemberEditableGroups(nextJobs, protected)
		default:
			return errors.New("该任务当前不能重试")
		}
		if err := c.persistCandidate(nextJobs, channel, paused, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.setPersistenceError(err)
			return err
		}
		if c.commitCandidate(nextJobs, folder, revision) {
			return nil
		}
	}
}

func (c *Controller) Skip(id string) error {
	if !c.opMu.TryLock() {
		return errors.New("扫描或移动操作正在进行，请稍后重试")
	}
	defer c.opMu.Unlock()
	for {
		c.mu.RLock()
		nextJobs := cloneJobsForPersistence(c.jobs)
		revision := c.queueRevision
		channel := c.channel
		paused := c.paused
		folder := c.folder
		activeSet := c.activeIDSetLocked()
		pendingRemoval := make(map[string]struct{}, len(c.pendingRemoval))
		for pid := range c.pendingRemoval {
			pendingRemoval[pid] = struct{}{}
		}
		c.mu.RUnlock()

		index := findJobIndexLocked(nextJobs, id)
		if index < 0 {
			return errors.New("该任务当前不能跳过")
		}
		if _, pending := pendingRemoval[id]; pending {
			return errors.New("该任务正在取消并删除")
		}
		_, isActive := activeSet[id]
		if isActive || (nextJobs[index].State != model.JobFailed && nextJobs[index].State != model.JobConfirming) {
			return errors.New("该任务当前不能跳过")
		}
		nextJobs[index].State = model.JobSkipped
		nextJobs[index].Error = ""
		nextJobs[index].Note = ""
		nextJobs[index].Staged = nil
		if err := c.persistCandidate(nextJobs, channel, paused, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.setPersistenceError(err)
			return err
		}
		if c.commitCandidate(nextJobs, folder, revision) {
			return nil
		}
	}
}

func (c *Controller) MarkSent(id string) error {
	if !c.opMu.TryLock() {
		return errors.New("扫描或移动操作正在进行，请稍后重试")
	}
	defer c.opMu.Unlock()
	for {
		c.mu.RLock()
		nextJobs := cloneJobsForPersistence(c.jobs)
		revision := c.queueRevision
		channel := c.channel
		paused := c.paused
		folder := c.folder
		pendingRemoval := make(map[string]struct{}, len(c.pendingRemoval))
		for pid := range c.pendingRemoval {
			pendingRemoval[pid] = struct{}{}
		}
		c.mu.RUnlock()

		index := findJobIndexLocked(nextJobs, id)
		if index < 0 {
			return errors.New("该任务不处于待确认状态")
		}
		if _, pending := pendingRemoval[id]; pending {
			return errors.New("该任务正在取消并删除")
		}
		if nextJobs[index].State != model.JobConfirming {
			return errors.New("该任务不处于待确认状态")
		}
		now := time.Now()
		nextJobs[index].State = model.JobSent
		nextJobs[index].Uploaded = nextJobs[index].Size
		nextJobs[index].CompletedAt = &now
		nextJobs[index].Error = ""
		nextJobs[index].Note = ""
		nextJobs[index].Staged = nil
		if err := c.persistCandidate(nextJobs, channel, paused, revision); err != nil {
			if errors.Is(err, errQueueChanged) {
				continue
			}
			c.setPersistenceError(err)
			return err
		}
		if c.commitCandidate(nextJobs, folder, revision) {
			return nil
		}
	}
}
