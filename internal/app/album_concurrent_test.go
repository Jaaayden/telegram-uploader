package app

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

type concurrentAlbumGateway struct {
	*fakeAlbumGateway
	maxConc int
}

func (g *concurrentAlbumGateway) MaxConcurrentSmallStages() int { return g.maxConc }

func TestAlbumConcurrentStagingPreservesOrderAndRespectsLimit(t *testing.T) {
	specs := make([]fixtureJob, 6)
	for i := range specs {
		specs[i] = fixtureJob{Name: string(rune('a'+i)) + ".mp4", RandomID: int64(2000 + i)}
	}
	jobs, _ := fixtureJobs(t, specs)
	for i := range jobs {
		jobs[i].GroupID = "grp-conc"
	}
	store := &memoryQueueStore{jobs: jobs, channel: testChannel()}
	base := newFakeAlbumGateway()
	var active, maxActive atomic.Int32
	base.stageFunc = func(ctx context.Context, req tgtransport.UploadRequest, progress func(model.Progress)) (model.StagedMedia, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if progress != nil {
			progress(model.Progress{BytesDone: 10, BytesTotal: 20, BytesPerSecond: 100, At: time.Now()})
		}
		time.Sleep(40 * time.Millisecond)
		active.Add(-1)
		return model.StagedMedia{DocumentID: req.RandomID * 10, AccessHash: 1, FileReference: []byte{1}}, nil
	}

	gateway := &concurrentAlbumGateway{fakeAlbumGateway: base, maxConc: 3}
	controller := newLoadedAlbumController(t, store, gateway)
	if err := controller.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitForSnapshot(t, controller, func(s Snapshot) bool {
		return !s.Running && allJobsState(s.Jobs, model.JobSent)
	})

	if got := maxActive.Load(); got < 2 || got > 3 {
		t.Fatalf("maxActive concurrent stages = %d, want in [2, 3]", got)
	}
	sends := base.SendCalls()
	if len(sends) != 1 || len(sends[0].items) != 6 {
		t.Fatalf("SendAlbum calls = %+v, want 1 call with 6 items", sends)
	}
	for i, item := range sends[0].items {
		if item.RandomID != jobs[i].RandomID {
			t.Fatalf("album item %d RandomID = %d, want %d", i, item.RandomID, jobs[i].RandomID)
		}
	}
}

func TestAlbumConcurrentStagingCancelSingleAndPauseNow(t *testing.T) {
	jobs, _ := fixtureJobs(t, []fixtureJob{
		{Name: "1.mp4", RandomID: 3001},
		{Name: "2.mp4", RandomID: 3002},
		{Name: "3.mp4", RandomID: 3003},
	})
	for i := range jobs {
		jobs[i].GroupID = "grp-conc-cancel"
	}
	store := &memoryQueueStore{jobs: jobs, channel: testChannel()}
	base := newFakeAlbumGateway()
	allStarted := make(chan struct{})
	var startedCount atomic.Int32
	base.stageFunc = func(ctx context.Context, req tgtransport.UploadRequest, _ func(model.Progress)) (model.StagedMedia, error) {
		if startedCount.Add(1) == 3 {
			close(allStarted)
		}
		if req.RandomID == 3002 {
			<-ctx.Done()
			return model.StagedMedia{}, ctx.Err()
		}
		time.Sleep(50 * time.Millisecond)
		return model.StagedMedia{DocumentID: req.RandomID, AccessHash: 1}, nil
	}

	gateway := &concurrentAlbumGateway{fakeAlbumGateway: base, maxConc: 3}
	controller := newLoadedAlbumController(t, store, gateway)
	if err := controller.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-allStarted
	if err := controller.CancelJob(jobs[1].ID); err != nil {
		t.Fatalf("CancelJob on concurrently staging member failed: %v", err)
	}
	snap := waitForSnapshot(t, controller, func(s Snapshot) bool { return !s.Running })
	if snap.Jobs[1].State != model.JobCancelled {
		t.Fatalf("cancelled member state = %s, want cancelled", snap.Jobs[1].State)
	}
	if snap.Jobs[0].State != model.JobSent || snap.Jobs[2].State != model.JobSent {
		t.Fatalf("siblings = %s, %s; want both sent", snap.Jobs[0].State, snap.Jobs[2].State)
	}
}

func TestAlbumConcurrentStagingSkipsLargeFiles(t *testing.T) {
	jobs, _ := fixtureJobs(t, []fixtureJob{
		{Name: "big.mp4", RandomID: 4001},
		{Name: "s1.mp4", RandomID: 4002},
		{Name: "s2.mp4", RandomID: 4003},
	})
	jobs[0].Size = tgtransport.BigFileThreshold + 1
	for i := range jobs {
		jobs[i].GroupID = "grp-mixed"
	}
	controller := newLoadedAlbumController(t, &memoryQueueStore{jobs: jobs, channel: testChannel()}, &concurrentAlbumGateway{
		fakeAlbumGateway: newFakeAlbumGateway(),
		maxConc:          4,
	})
	work := controller.nextWork(true)
	if work.kind != workStageAlbumMember || work.job.ID != jobs[0].ID {
		t.Fatalf("first work = %+v, want solo workStageAlbumMember for big.mp4", work)
	}

	// Once big.mp4 is staged, the two trailing small files batch together.
	var mu sync.Mutex
	mu.Lock()
	controller.jobs[0].Staged = &model.StagedMedia{DocumentID: 1}
	mu.Unlock()
	work = controller.nextWork(true)
	if work.kind != workStageAlbumBatch || len(work.batch) != 2 {
		t.Fatalf("second work = %+v, want workStageAlbumBatch of 2 small files", work)
	}
}
