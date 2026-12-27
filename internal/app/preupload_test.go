package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/model"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

type fakePreuploadGateway struct {
	*fakeGateway
	mu         sync.Mutex
	preupload  func(context.Context, tgtransport.UploadRequest, func(model.Progress)) (*tgtransport.PreparedUpload, error)
	commit     func(context.Context, *tgtransport.PreparedUpload, tgtransport.UploadRequest) (int, error)
	preuploads []tgtransport.UploadRequest
	commits    []tgtransport.UploadRequest
}

func (g *fakePreuploadGateway) PreuploadVideo(ctx context.Context, req tgtransport.UploadRequest, progress func(model.Progress)) (*tgtransport.PreparedUpload, error) {
	g.mu.Lock()
	g.preuploads = append(g.preuploads, req)
	fn := g.preupload
	g.mu.Unlock()
	if fn != nil {
		return fn(ctx, req, progress)
	}
	return &tgtransport.PreparedUpload{}, nil
}

func (g *fakePreuploadGateway) CommitPreparedVideo(ctx context.Context, prepared *tgtransport.PreparedUpload, req tgtransport.UploadRequest) (int, error) {
	g.mu.Lock()
	g.commits = append(g.commits, req)
	fn := g.commit
	g.mu.Unlock()
	if req.BeforeSend != nil {
		if err := req.BeforeSend(); err != nil {
			return 0, err
		}
	}
	if fn != nil {
		return fn(ctx, prepared, req)
	}
	return int(req.RandomID), nil
}

func TestSingleVideoLookaheadOverlapsAndUsesFreshCaption(t *testing.T) {
	jobs, _ := fixtureJobs(t, []fixtureJob{
		{Name: "first.mp4", RandomID: 5001},
		{Name: "second.mp4", RandomID: 5002},
	})
	store := &memoryQueueStore{jobs: jobs, channel: testChannel()}
	preuploadStarted := make(chan struct{})
	var preStartedOnce sync.Once
	firstRelease := make(chan struct{})
	gateway := &fakePreuploadGateway{fakeGateway: &fakeGateway{}}
	gateway.upload = func(_ context.Context, req tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		if err := req.BeforeSend(); err != nil {
			return 0, err
		}
		// Wait briefly for lookahead to begin while first is in JobSending.
		select {
		case <-preuploadStarted:
		case <-time.After(2 * time.Second):
			return 0, errors.New("lookahead did not start for second video")
		}
		<-firstRelease
		return 101, nil
	}
	gateway.preupload = func(_ context.Context, req tgtransport.UploadRequest, _ func(model.Progress)) (*tgtransport.PreparedUpload, error) {
		if req.RandomID == 5002 {
			preStartedOnce.Do(func() { close(preuploadStarted) })
		}
		return &tgtransport.PreparedUpload{}, nil
	}
	var committedCaption string
	gateway.commit = func(_ context.Context, _ *tgtransport.PreparedUpload, req tgtransport.UploadRequest) (int, error) {
		committedCaption = req.Caption
		return 102, nil
	}

	controller := newLoadedAlbumController(t, store, gateway)
	if err := controller.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-preuploadStarted
	// Edit second job's caption while first is still sending; CommitPreparedVideo must use the new one.
	if _, err := controller.SetCaptions([]CaptionEdit{{ID: jobs[1].ID, Caption: "updated caption", Custom: true}}); err != nil {
		t.Fatal(err)
	}
	close(firstRelease)

	snap := waitForSnapshot(t, controller, func(s Snapshot) bool {
		return !s.Running && allJobsState(s.Jobs, model.JobSent)
	})
	if snap.Jobs[0].MessageID != 101 || snap.Jobs[1].MessageID != 102 {
		t.Fatalf("message IDs = %d, %d; want 101, 102", snap.Jobs[0].MessageID, snap.Jobs[1].MessageID)
	}
	if committedCaption != "updated caption" {
		t.Fatalf("committed caption = %q, want %q", committedCaption, "updated caption")
	}
}

func TestSingleVideoLookaheadFallsBackOnPreuploadError(t *testing.T) {
	jobs, _ := fixtureJobs(t, []fixtureJob{
		{Name: "a.mp4", RandomID: 6001},
		{Name: "b.mp4", RandomID: 6002},
	})
	store := &memoryQueueStore{jobs: jobs, channel: testChannel()}
	gateway := &fakePreuploadGateway{fakeGateway: &fakeGateway{}}
	gateway.upload = func(_ context.Context, req tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		if err := req.BeforeSend(); err != nil {
			return 0, err
		}
		return int(req.RandomID), nil
	}
	gateway.preupload = func(_ context.Context, _ tgtransport.UploadRequest, _ func(model.Progress)) (*tgtransport.PreparedUpload, error) {
		return nil, errors.New("transient preupload failure")
	}

	controller := newLoadedAlbumController(t, store, gateway)
	if err := controller.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap := waitForSnapshot(t, controller, func(s Snapshot) bool {
		return !s.Running && allJobsState(s.Jobs, model.JobSent)
	})
	if snap.Jobs[0].MessageID != 6001 || snap.Jobs[1].MessageID != 6002 {
		t.Fatalf("fallback upload failed: %+v", snap.Jobs)
	}
}

func TestSingleVideoLookaheadAbortsCleanlyOnPause(t *testing.T) {
	jobs, _ := fixtureJobs(t, []fixtureJob{
		{Name: "a.mp4", RandomID: 7001},
		{Name: "b.mp4", RandomID: 7002},
	})
	store := &memoryQueueStore{jobs: jobs, channel: testChannel()}
	preStarted := make(chan struct{})
	preCancelled := make(chan struct{})
	firstSending := make(chan struct{})
	releaseFirst := make(chan struct{})
	gateway := &fakePreuploadGateway{fakeGateway: &fakeGateway{}}
	gateway.upload = func(_ context.Context, req tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		if err := req.BeforeSend(); err != nil {
			return 0, err
		}
		close(firstSending)
		<-releaseFirst
		return 701, nil
	}
	gateway.preupload = func(ctx context.Context, _ tgtransport.UploadRequest, _ func(model.Progress)) (*tgtransport.PreparedUpload, error) {
		close(preStarted)
		<-ctx.Done()
		close(preCancelled)
		return nil, ctx.Err()
	}

	controller := newLoadedAlbumController(t, store, gateway)
	if err := controller.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-firstSending
	<-preStarted
	if err := controller.Pause(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-preCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("Pause did not cancel running lookahead pre-upload")
	}
	close(releaseFirst)
	snap := waitForSnapshot(t, controller, func(s Snapshot) bool { return !s.Running })
	if snap.Jobs[0].State != model.JobSent || snap.Jobs[1].State != model.JobQueued {
		t.Fatalf("states after soft pause = %s, %s; want sent, queued", snap.Jobs[0].State, snap.Jobs[1].State)
	}
}
