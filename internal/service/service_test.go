package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	coreapp "github.com/Jaaayden/telegram-uploader/internal/app"
	"github.com/Jaaayden/telegram-uploader/internal/demo"
	"github.com/Jaaayden/telegram-uploader/internal/model"
	"github.com/Jaaayden/telegram-uploader/internal/mover"
	"github.com/Jaaayden/telegram-uploader/internal/platform"
	"github.com/Jaaayden/telegram-uploader/internal/queue"
	"github.com/Jaaayden/telegram-uploader/internal/scanner"
	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

// fakeClient is a controllable Telegram transport.
type fakeClient struct {
	config  tgtransport.Config
	ready   chan struct{}
	fail    chan error
	binding chan tgtransport.BindingEvent
	onRun   func()
	upload  func(context.Context, tgtransport.UploadRequest, func(model.Progress)) (int, error)

	mu          sync.Mutex
	concurrency int
}

func newFakeClient(config tgtransport.Config) *fakeClient {
	return &fakeClient{
		config:  config,
		ready:   make(chan struct{}),
		fail:    make(chan error, 1),
		binding: make(chan tgtransport.BindingEvent, 1),
	}
}

func (c *fakeClient) Run(ctx context.Context) error {
	if c.onRun != nil {
		c.onRun()
	}
	select {
	case err := <-c.fail:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *fakeClient) WaitReady(ctx context.Context) (tgtransport.Identity, error) {
	select {
	case <-c.ready:
		return tgtransport.Identity{BotID: 1, Username: "test_bot", MaxUploadBytes: demo.MaxUploadBytes, MaxUploadExact: true}, nil
	case <-ctx.Done():
		return tgtransport.Identity{}, ctx.Err()
	}
}

func (c *fakeClient) BeginChannelBinding() (string, error)           { return "TGUP_VERIFY_TEST", nil }
func (c *fakeClient) BindingEvents() <-chan tgtransport.BindingEvent { return c.binding }
func (c *fakeClient) ValidateChannel(_ context.Context, channel model.Channel) (model.Channel, error) {
	return channel, nil
}

func (c *fakeClient) SetUploadConcurrency(value int) int {
	c.mu.Lock()
	c.concurrency = value
	c.mu.Unlock()
	return value
}

func (c *fakeClient) EffectiveUploadConcurrency() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.concurrency == tgtransport.UploadConcurrencyAuto {
		return tgtransport.DefaultAutoConcurrencyInitial
	}
	return c.concurrency
}

func (c *fakeClient) UploadVideo(ctx context.Context, request tgtransport.UploadRequest, progress func(model.Progress)) (int, error) {
	if c.upload != nil {
		return c.upload(ctx, request, progress)
	}
	if request.BeforeSend != nil {
		if err := request.BeforeSend(); err != nil {
			return 0, err
		}
	}
	return 7, nil
}

type fakeHost struct {
	mu     sync.Mutex
	folder string
	files  []string
	quit   int
}

func (h *fakeHost) PickFolder(string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.folder, nil
}
func (h *fakeHost) PickFiles(string) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.files, nil
}
func (h *fakeHost) OpenPath(string) error { return nil }
func (h *fakeHost) OpenURL(string) error  { return nil }
func (h *fakeHost) Quit() {
	h.mu.Lock()
	h.quit++
	h.mu.Unlock()
}

type noSleep struct{}

func (noSleep) Stop() error { return nil }

type harness struct {
	t          *testing.T
	service    *Service
	controller *coreapp.Controller
	host       *fakeHost
	paths      coreapp.Paths
	root       string

	mu      sync.Mutex
	clients []*fakeClient
	events  []emitted
}

type emitted struct {
	name    string
	payload any
}

func newHarness(t *testing.T, secrets Secrets) *harness {
	t.Helper()
	root := t.TempDir()
	h := &harness{t: t, host: &fakeHost{}, root: root}
	h.paths = coreapp.Paths{
		Root:     root,
		Settings: filepath.Join(root, "settings.json"),
		Queue:    filepath.Join(root, "queue.json"),
		Session:  filepath.Join(root, "session.enc"),
	}
	h.controller = coreapp.NewController(queue.NewStore(h.paths.Queue), mover.New())
	if err := h.controller.Load(); err != nil {
		t.Fatal(err)
	}
	if secrets == nil {
		secrets = demo.NewSecrets()
	}
	service, err := New(Options{
		Controller: h.controller,
		Paths:      h.paths,
		Secrets:    secrets,
		Host:       h.host,
		NewClient: func(config tgtransport.Config, _ tgtransport.Events) (Client, error) {
			if config.AppID == 666 {
				return nil, errors.New("API ID 无效")
			}
			client := newFakeClient(config)
			h.mu.Lock()
			h.clients = append(h.clients, client)
			h.mu.Unlock()
			return client, nil
		},
		PreventSleep: func() (platform.SleepGuard, error) { return noSleep{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	service.SetEmitter(func(name string, payload any) {
		h.mu.Lock()
		h.events = append(h.events, emitted{name, payload})
		h.mu.Unlock()
	})
	h.service = service
	t.Cleanup(func() { service.Shutdown(true) })
	return h
}

func (h *harness) client(index int) *fakeClient {
	h.t.Helper()
	var found *fakeClient
	h.eventually("client "+fmt.Sprint(index), func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.clients) > index {
			found = h.clients[index]
		}
		return found != nil
	})
	return found
}

func (h *harness) eventually(what string, condition func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

func (h *harness) status() string { return h.service.State().Connection.Status }

func (h *harness) call(method string, params any) (any, error) {
	h.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.service.Handle(method, raw)
}

func (h *harness) saveCredentials(apiID int) {
	h.t.Helper()
	if err := h.service.updateSettings(func(settings *coreapp.Settings) { settings.APIID = apiID }); err != nil {
		h.t.Fatal(err)
	}
}

// seed writes n sparse videos and queues them.
func (h *harness) seed(n int) []model.Job {
	h.t.Helper()
	folder := filepath.Join(h.root, "videos")
	samples := make([]demo.Sample, n)
	for index := range samples {
		samples[index] = demo.Sample{Name: fmt.Sprintf("video %04d.mp4", index+1), Size: 4096}
	}
	if err := demo.WriteSamples(folder, samples); err != nil {
		h.t.Fatal(err)
	}
	jobs, err := scanner.Scan(folder, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.controller.AddJobs(jobs); err != nil {
		h.t.Fatal(err)
	}
	return jobs
}

func (h *harness) connect() *fakeClient {
	h.t.Helper()
	h.saveCredentials(42)
	h.service.Start()
	client := h.client(0)
	close(client.ready)
	h.eventually("connected", func() bool { return h.status() == "connected" })
	return client
}

func TestStartsUnconfiguredWithoutCredentials(t *testing.T) {
	h := newHarness(t, &demo.Secrets{})
	h.service.Start()
	if got := h.status(); got != "unconfigured" {
		t.Fatalf("status = %q, want unconfigured", got)
	}
	if err := h.service.StartUploads(); err == nil {
		t.Fatal("starting an empty, unconfigured queue must fail")
	}
}

func TestAutoConnectsAndReportsIdentity(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	state := h.service.State()
	if state.Connection.Bot != "test_bot" || state.Connection.MaxBytes != demo.MaxUploadBytes {
		t.Fatalf("unexpected connection view: %+v", state.Connection)
	}
	if state.Settings.HasAPIHash != true || state.Settings.HasBotToken != true {
		t.Fatal("stored secrets must be reported as present")
	}
	encoded, _ := json.Marshal(state)
	for _, secret := range []string{"demo-api-hash", "1:demo-token"} {
		if contains(string(encoded), secret) {
			t.Fatalf("state leaks the secret %q to the interface", secret)
		}
	}
}

func contains(haystack, needle string) bool {
	for index := 0; index+len(needle) <= len(haystack); index++ {
		if haystack[index:index+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestTransientFailureSchedulesRetryAndConfigErrorDoesNot(t *testing.T) {
	h := newHarness(t, nil)
	client := h.connect()
	client.fail <- io.ErrUnexpectedEOF
	h.eventually("retrying", func() bool { return h.status() == "retrying" })
	if h.service.State().Connection.RetryAt == 0 {
		t.Fatal("a retry must expose when it will happen")
	}

	// Reconnect immediately instead of waiting for the back-off timer.
	if err := h.service.Reconnect(); err != nil {
		t.Fatal(err)
	}
	second := h.client(1)
	second.fail <- errors.New("AUTH_KEY_UNREGISTERED")
	h.eventually("error", func() bool { return h.status() == "error" })
	time.Sleep(50 * time.Millisecond)
	h.mu.Lock()
	clients := len(h.clients)
	h.mu.Unlock()
	if clients != 2 {
		t.Fatalf("a permanent error must not be retried; %d clients were created", clients)
	}
}

func TestSaveConnectionReplacesRunningClient(t *testing.T) {
	h := newHarness(t, nil)
	first := h.connect()
	token := "2:another-token"
	if err := h.service.SaveConnection(ConnectionInput{APIID: 43, BotToken: &token, ProxyEnabled: true, ProxyAddress: "127.0.0.1:1080"}); err != nil {
		t.Fatal(err)
	}
	second := h.client(1)
	if second == first || second.config.AppID != 43 || second.config.BotToken != token || second.config.Proxy == nil {
		t.Fatalf("replacement client has the wrong configuration: %+v", second.config)
	}
	if second.config.APIHash != "demo-api-hash" {
		t.Fatal("an empty API Hash field must keep the stored one")
	}
	close(second.ready)
	h.eventually("reconnected", func() bool { return h.status() == "connected" })
	if h.service.settingsCopy().APIID != 43 {
		t.Fatal("settings were not persisted")
	}

	if err := h.service.SaveConnection(ConnectionInput{APIID: 0}); err == nil {
		t.Fatal("an invalid API ID must be rejected")
	}
	if err := h.service.SaveConnection(ConnectionInput{APIID: 5, ProxyEnabled: true}); err == nil {
		t.Fatal("an enabled proxy without address must be rejected")
	}
}

func TestInvalidConfigurationIsReportedNotRetried(t *testing.T) {
	h := newHarness(t, nil)
	h.saveCredentials(666)
	h.service.Start()
	h.eventually("error", func() bool { return h.status() == "error" })
}

func TestUploadLimitIsLiveAndPersisted(t *testing.T) {
	h := newHarness(t, nil)
	client := h.connect()
	if client.config.RateLimiter == nil || client.config.RateLimiter.Limit() != 0 {
		t.Fatal("the client must share the service's limiter, initially unlimited")
	}
	if _, err := h.call("setUploadLimit", map[string]int{"kbps": 2048}); err != nil {
		t.Fatal(err)
	}
	if got := client.config.RateLimiter.Limit(); got != 2048<<10 {
		t.Fatalf("limiter = %d bytes/s, want %d", got, 2048<<10)
	}
	saved, err := coreapp.LoadSettings(h.paths.Settings)
	if err != nil || saved.UploadLimitKBps != 2048 {
		t.Fatalf("limit not persisted: %+v %v", saved, err)
	}
	for _, bad := range []int{-1, coreapp.MaxUploadLimitKBps + 1} {
		if _, err := h.call("setUploadLimit", map[string]int{"kbps": bad}); err == nil {
			t.Fatalf("limit %d must be rejected", bad)
		}
	}
	if _, err := h.call("setConcurrency", map[string]int{"value": 0}); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	autoConc := client.concurrency
	client.mu.Unlock()
	if autoConc != 0 {
		t.Fatalf("client auto concurrency = %d, want 0", autoConc)
	}
	if state := h.service.State(); state.Settings.Concurrency != 0 || state.Settings.EffectiveConcurrency != tgtransport.DefaultAutoConcurrencyInitial {
		t.Fatalf("auto state = %+v, want concurrency=0 effective=%d", state.Settings, tgtransport.DefaultAutoConcurrencyInitial)
	}
	if _, err := h.call("setConcurrency", map[string]int{"value": 12}); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	concurrency := client.concurrency
	client.mu.Unlock()
	if concurrency != 12 {
		t.Fatalf("client concurrency = %d, want 12", concurrency)
	}
	if _, err := h.call("setConcurrency", map[string]int{"value": 5}); err == nil {
		t.Fatal("unsupported concurrency must be rejected")
	}
}

func TestInitReturnsFullQueueAndLaterEventsOnlyChanges(t *testing.T) {
	h := newHarness(t, nil)
	jobs := h.seed(6)
	h.connect()
	result, err := h.call("init", nil)
	if err != nil {
		t.Fatal(err)
	}
	init := result.(InitView)
	if len(init.Jobs.Upsert) != 6 || len(init.Jobs.Order) != 6 {
		t.Fatalf("init returned %d rows / %d ids, want 6 / 6", len(init.Jobs.Upsert), len(init.Jobs.Order))
	}

	if err := h.controller.CancelJob(jobs[2].ID); err != nil {
		t.Fatal(err)
	}
	var delta *JobsDelta
	h.eventually("jobs delta", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, event := range h.events {
			if candidate, ok := event.payload.(*JobsDelta); ok && event.name == "jobs" && candidate.Rev > init.Jobs.Rev {
				delta = candidate
			}
		}
		return delta != nil
	})
	if len(delta.Upsert) != 1 || delta.Upsert[0].ID != jobs[2].ID || delta.Upsert[0].State != string(model.JobCancelled) {
		t.Fatalf("delta should carry exactly the cancelled row: %+v", delta.Upsert)
	}
	if delta.Order != nil {
		t.Fatal("the order must not be resent when membership did not change")
	}

	message, err := h.service.RemoveJobs([]string{jobs[0].ID})
	if err != nil || message == "" {
		t.Fatalf("RemoveJobs = %q, %v", message, err)
	}
	h.eventually("order delta", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, event := range h.events {
			if candidate, ok := event.payload.(*JobsDelta); ok && len(candidate.Order) == 5 {
				return true
			}
		}
		return false
	})
}

func (h *harness) waitForSnapshot(jobs int) {
	h.t.Helper()
	h.eventually("snapshot", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return len(h.service.snapshot.Jobs) == jobs
	})
}

func TestAddFolderMarksDuplicatesAndSkipsThemByDefault(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(3)
	h.connect()
	h.waitForSnapshot(3)
	h.host.folder = filepath.Join(h.root, "videos")
	if err := demo.WriteSamples(h.host.folder, []demo.Sample{{Name: "video 0009.mp4", Size: 4096}, {Name: "video 0010.mp4", Size: 4096}}); err != nil {
		t.Fatal(err)
	}
	scan, err := h.service.AddFolder()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Candidates) != 5 {
		t.Fatalf("scan found %d candidates, want 5", len(scan.Candidates))
	}
	for index, candidate := range scan.Candidates {
		if want := index < 3; candidate.Duplicate != want || candidate.Replaceable != want {
			t.Fatalf("candidate %d duplicate/replaceable = %v/%v, want %v", index, candidate.Duplicate, candidate.Replaceable, want)
		}
		if candidate.Duplicate && candidate.DuplicateState != string(model.JobQueued) {
			t.Fatalf("candidate %d reports state %q", index, candidate.DuplicateState)
		}
	}
	// Index 0 is a duplicate and 99 is out of range; only index 4 is added.
	message, err := h.service.AddCandidates(scan.Token, []int{0, 4, 4, 99}, false, false, 10, "photo", "convert")
	if err != nil || message != "已添加 1 个文件" {
		t.Fatalf("AddCandidates = %q, %v", message, err)
	}
	if _, err := h.service.AddCandidates(scan.Token, []int{3}, false, false, 10, "photo", "convert"); err == nil {
		t.Fatal("a scan token must be single-use")
	}
	if got := len(h.controller.Snapshot().Jobs); got != 4 {
		t.Fatalf("queue has %d jobs, want 4", got)
	}

	h.host.folder = ""
	cancelled, err := h.service.AddFolder()
	if err != nil || !cancelled.Cancelled {
		t.Fatalf("a dismissed folder chooser must report cancellation: %+v %v", cancelled, err)
	}
}

func TestReplacingDuplicatesRequeuesThemAsNewEntries(t *testing.T) {
	h := newHarness(t, nil)
	jobs := h.seed(3)
	h.connect()
	h.waitForSnapshot(3)
	// One entry was already handled; replacing it must queue it again.
	if err := h.controller.CancelJob(jobs[1].ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("cancelled", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return h.service.snapshot.Jobs[1].State == model.JobCancelled
	})

	h.host.files = []string{jobs[1].Path, jobs[2].Path}
	scan, err := h.service.AddFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Candidates) != 2 || !scan.Candidates[0].Duplicate || scan.Candidates[0].DuplicateState != string(model.JobCancelled) {
		t.Fatalf("unexpected scan: %+v", scan.Candidates)
	}
	message, err := h.service.AddCandidates(scan.Token, []int{0, 1}, true, false, 10, "photo", "convert")
	if err != nil {
		t.Fatal(err)
	}
	if message != "已添加 2 个文件（其中 2 个替换了队列里的旧条目）" {
		t.Fatalf("message = %q", message)
	}
	queue := h.controller.Snapshot().Jobs
	if len(queue) != 3 {
		t.Fatalf("queue has %d jobs, want 3 (replaced, not duplicated)", len(queue))
	}
	if queue[0].ID != jobs[0].ID {
		t.Fatal("the untouched entry must keep its place")
	}
	for _, job := range queue[1:] {
		if job.ID == jobs[1].ID || job.ID == jobs[2].ID {
			t.Fatal("replaced entries must be new jobs with fresh identities")
		}
		if job.State != model.JobQueued {
			t.Fatalf("replaced entry is %q, want queued", job.State)
		}
	}
}

func TestEntriesInFlightAreNeverReplaced(t *testing.T) {
	h := newHarness(t, nil)
	jobs := h.seed(2)
	if err := h.controller.SetChannel(demo.Channel); err != nil {
		t.Fatal(err)
	}
	client := h.connect()
	release := make(chan struct{})
	client.upload = func(ctx context.Context, _ tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		select {
		case <-release:
			return 1, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	defer close(release)
	h.waitForSnapshot(2)
	if err := h.service.StartUploads(); err != nil {
		t.Fatal(err)
	}
	h.eventually("uploading", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return h.service.snapshot.Jobs[0].State == model.JobUploading
	})

	scan, err := h.service.ScanPaths([]string{jobs[0].Path, jobs[1].Path})
	if err != nil {
		t.Fatal(err)
	}
	if scan.Candidates[0].Replaceable || !scan.Candidates[1].Replaceable {
		t.Fatalf("only the waiting entry is replaceable: %+v", scan.Candidates)
	}
	message, err := h.service.AddCandidates(scan.Token, []int{0, 1}, true, false, 10, "photo", "convert")
	if err != nil {
		t.Fatal(err)
	}
	if message != "已添加 1 个文件（其中 1 个替换了队列里的旧条目）；1 个仍在队列中处理，已跳过" {
		t.Fatalf("message = %q", message)
	}
	queue := h.controller.Snapshot().Jobs
	if len(queue) != 2 || queue[0].ID != jobs[0].ID || queue[0].State != model.JobUploading {
		t.Fatalf("the uploading entry must be left alone: %+v", queue)
	}
}

func TestSimilarFilesAndDroppedPathsAreReported(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(2)
	h.connect()
	h.waitForSnapshot(2)
	// A copy of a queued video in another folder: same name and size.
	other := filepath.Join(h.root, "copies")
	if err := demo.WriteSamples(other, []demo.Sample{{Name: "video 0001.mp4", Size: 4096}, {Name: "fresh.mp4", Size: 4096}}); err != nil {
		t.Fatal(err)
	}
	h.service.DropPaths([]string{other, filepath.Join(other, "fresh.mp4"), filepath.Join(h.root, "settings.json")})
	var scan ScanView
	h.eventually("scan event", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, event := range h.events {
			if view, ok := event.payload.(ScanView); ok && event.name == "scan" {
				scan = view
				return true
			}
		}
		return false
	})
	if len(scan.Candidates) != 2 || scan.Ignored != 1 {
		t.Fatalf("drop: %d candidates, %d ignored; want 2 and 1: %+v", len(scan.Candidates), scan.Ignored, scan)
	}
	for _, candidate := range scan.Candidates {
		if candidate.Duplicate {
			t.Fatalf("a different path is not a duplicate: %+v", candidate)
		}
		if want := candidate.Name == "video 0001.mp4"; candidate.Similar != want {
			t.Fatalf("%s similar = %v, want %v", candidate.Name, candidate.Similar, want)
		}
	}
}

// TestScanAgainstLargeQueueStaysLinear guards the duplicate check: comparing
// every candidate with every queued entry would be quadratic.
func TestScanAgainstLargeQueueStaysLinear(t *testing.T) {
	const queued, dropped = 5000, 300
	h := newHarness(t, nil)
	folder := filepath.Join(h.root, "drop")
	samples := make([]demo.Sample, dropped)
	paths := make([]string, dropped)
	for index := range samples {
		samples[index] = demo.Sample{Name: fmt.Sprintf("clip %04d.mp4", index), Size: 4096}
		paths[index] = filepath.Join(folder, samples[index].Name)
	}
	if err := demo.WriteSamples(folder, samples); err != nil {
		t.Fatal(err)
	}
	h.service.mu.Lock()
	h.service.snapshot.Jobs = make([]model.Job, queued)
	for index := range h.service.snapshot.Jobs {
		path := fmt.Sprintf("/videos/video %05d.mp4", index)
		if index < 100 {
			path = paths[index] // the first hundred dropped files are queued already
		}
		h.service.snapshot.Jobs[index] = model.Job{ID: fmt.Sprintf("job-%05d", index), Name: filepath.Base(path), Path: path, Size: 700 << 20, State: model.JobQueued}
	}
	h.service.mu.Unlock()

	started := time.Now()
	scan, err := h.service.ScanPaths(paths)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	duplicates := 0
	for _, candidate := range scan.Candidates {
		if candidate.Duplicate {
			duplicates++
		}
	}
	t.Logf("%d dropped files against %d queued: %v (includes reading %d files from disk)", dropped, queued, elapsed, dropped)
	if duplicates != 100 || len(scan.Candidates) != dropped {
		t.Fatalf("found %d duplicates among %d candidates, want 100 of %d", duplicates, len(scan.Candidates), dropped)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("scan took %v", elapsed)
	}
}

func TestStartUploadsRequiresConnectionAndChannelThenRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(2)
	h.saveCredentials(42)
	h.service.Start()
	client := h.client(0)
	h.eventually("snapshot", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return h.service.stats.Runnable
	})
	if err := h.service.StartUploads(); err == nil {
		t.Fatal("uploads must not start before Telegram is connected")
	}
	close(client.ready)
	h.eventually("connected", func() bool { return h.status() == "connected" })
	if err := h.service.StartUploads(); err == nil {
		t.Fatal("uploads must not start before a channel is bound")
	}
	client.binding <- tgtransport.BindingEvent{Channel: demo.Channel}
	h.eventually("channel bound", func() bool { return h.service.State().Channel.ID == demo.Channel.ID })
	if err := h.service.StartUploads(); err != nil {
		t.Fatal(err)
	}
	h.eventually("all sent", func() bool {
		snapshot := h.controller.Snapshot()
		for _, job := range snapshot.Jobs {
			if job.State != model.JobSent {
				return false
			}
		}
		return !snapshot.Running
	})
}

func TestDueScheduleStartsOnceEverythingIsReady(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(1)
	if err := h.controller.SetChannel(demo.Channel); err != nil {
		t.Fatal(err)
	}
	if err := h.service.SetSchedule(time.Now().Add(-time.Minute).Unix()); err == nil {
		t.Fatal("a schedule in the past must be rejected")
	}
	// Persist a schedule that is already due, as after a restart.
	if err := h.service.updateSettings(func(settings *coreapp.Settings) {
		settings.APIID = 42
		settings.ScheduledStartUnix = time.Now().Add(-time.Second).Unix()
	}); err != nil {
		t.Fatal(err)
	}
	h.service.Start()
	if view := h.service.State().Schedule; view.At == 0 || !view.Due {
		t.Fatalf("restored schedule should be due: %+v", view)
	}
	close(h.client(0).ready)
	h.eventually("scheduled upload finished", func() bool {
		jobs := h.controller.Snapshot().Jobs
		return len(jobs) == 1 && jobs[0].State == model.JobSent
	})
	h.eventually("schedule consumed", func() bool {
		return h.service.State().Schedule.At == 0 && h.service.settingsCopy().ScheduledStartUnix == 0
	})
}

func TestCloseRequestAsksWhileUploading(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(1)
	if err := h.controller.SetChannel(demo.Channel); err != nil {
		t.Fatal(err)
	}
	client := h.connect()
	release := make(chan struct{})
	client.upload = func(ctx context.Context, _ tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		select {
		case <-release:
			return 1, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if !h.service.CloseRequested() {
		t.Fatal("an idle application must close without asking")
	}
	h.eventually("runnable", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return h.service.stats.Runnable
	})
	if err := h.service.StartUploads(); err != nil {
		t.Fatal(err)
	}
	h.eventually("running", func() bool { return h.controller.Snapshot().Running })
	if h.service.CloseRequested() {
		t.Fatal("closing during an upload must ask first")
	}
	if _, err := h.call("quit", nil); err != nil {
		t.Fatal(err)
	}
	if h.host.quit != 1 {
		t.Fatal("quit must close the window")
	}
	if _, err := h.call("init", nil); err == nil {
		t.Fatal("requests after shutdown must be refused")
	}
	close(release)
}

// TestJobDiffScalesWithChangesNotQueueLength guards the hot path that runs on
// every queue change: one pass over the queue and a payload that only contains
// the changed rows.
func TestJobDiffScalesWithChangesNotQueueLength(t *testing.T) {
	const total = 5000
	h := newHarness(t, nil)
	jobs := make([]model.Job, total)
	for index := range jobs {
		jobs[index] = model.Job{
			ID: fmt.Sprintf("job-%05d", index), Name: fmt.Sprintf("video %05d.mp4", index),
			Path: fmt.Sprintf("/videos/video %05d.mp4", index), Size: 700 << 20, State: model.JobQueued,
		}
	}
	s := h.service
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshot.Jobs = jobs
	full := s.fullJobsLocked()
	if len(full.Upsert) != total || len(full.Order) != total {
		t.Fatalf("full sync returned %d rows", len(full.Upsert))
	}
	if delta := s.diffJobsLocked(); delta != nil {
		t.Fatal("an unchanged queue must produce no event")
	}

	s.snapshot.Jobs[2500].State = model.JobUploading
	started := time.Now()
	delta := s.diffJobsLocked()
	elapsed := time.Since(started)
	if delta == nil || len(delta.Upsert) != 1 || delta.Order != nil {
		t.Fatalf("one changed row must produce a one-row delta: %+v", delta)
	}
	encoded, _ := json.Marshal(delta)
	fullEncoded, _ := json.Marshal(full)
	t.Logf("%d jobs: diff took %v; delta payload %d bytes, full payload %d bytes", total, elapsed, len(encoded), len(fullEncoded))
	if len(encoded) > 1024 {
		t.Fatalf("delta payload is %d bytes for one changed row", len(encoded))
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("diff over %d jobs took %v", total, elapsed)
	}

	s.snapshot.Jobs = s.snapshot.Jobs[1:]
	delta = s.diffJobsLocked()
	if delta == nil || len(delta.Order) != total-1 || len(delta.Upsert) != 0 {
		t.Fatal("a removal must resend the order and no rows")
	}
	if len(s.sentJobs) != total-1 {
		t.Fatalf("baseline keeps %d rows after a removal; it must not grow without bound", len(s.sentJobs))
	}
}

// A schedule can be set while uploading: the queue pauses at once and goes on
// by itself when the time comes — no cancelling or resetting needed.
func TestScheduleOnRunningQueuePausesNowAndResumesAtThatTime(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(2)
	if err := h.controller.SetChannel(demo.Channel); err != nil {
		t.Fatal(err)
	}
	client := h.connect()
	started := make(chan struct{})
	var once sync.Once
	client.upload = func(ctx context.Context, request tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		interrupted := false
		once.Do(func() {
			close(started)
			<-ctx.Done() // still uploading when the schedule is set
			interrupted = true
		})
		if interrupted {
			return 0, ctx.Err()
		}
		if err := request.BeforeSend(); err != nil {
			return 0, err
		}
		return 1, nil
	}
	h.waitForSnapshot(2)
	if err := h.service.StartUploads(); err != nil {
		t.Fatal(err)
	}
	<-started

	at := time.Now().Add(2 * time.Second)
	if err := h.service.SetSchedule(at.Unix()); err != nil {
		t.Fatalf("a schedule must be accepted while uploading: %v", err)
	}
	h.eventually("paused", func() bool {
		snapshot := h.controller.Snapshot()
		return !snapshot.Running && snapshot.Paused && snapshot.Jobs[0].State == model.JobInterrupted
	})
	if view := h.service.State().Schedule; view.At == 0 || view.Due {
		t.Fatalf("the schedule should be pending: %+v", view)
	}
	h.eventually("resumed and finished at the scheduled time", func() bool {
		snapshot := h.controller.Snapshot()
		return !snapshot.Running && snapshot.Jobs[0].State == model.JobSent && snapshot.Jobs[1].State == model.JobSent
	})
	if time.Now().Before(at.Truncate(time.Second)) {
		t.Fatal("the queue resumed before the scheduled time")
	}
	if h.service.State().Schedule.At != 0 {
		t.Fatal("the schedule must be consumed once it fired")
	}
}

func TestScheduleOnPausedQueueResumesIt(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(1)
	if err := h.controller.SetChannel(demo.Channel); err != nil {
		t.Fatal(err)
	}
	h.connect()
	h.waitForSnapshot(1)
	// Paused before anything ran, e.g. started by mistake and paused at once.
	if err := h.service.PauseUploads(false); err != nil {
		t.Fatal(err)
	}
	h.eventually("paused", func() bool { return h.controller.Snapshot().Paused })
	if err := h.service.SetSchedule(time.Now().Add(2 * time.Second).Unix()); err != nil {
		t.Fatalf("a schedule must be accepted on a paused queue: %v", err)
	}
	h.eventually("resumed by the schedule", func() bool {
		snapshot := h.controller.Snapshot()
		return !snapshot.Running && !snapshot.Paused && snapshot.Jobs[0].State == model.JobSent
	})
}

// A due schedule is retried from several places at once when the application
// starts (the queue snapshot arrives, the connection comes up). None of those
// attempts may be dropped, or the schedule stays due and never starts.
func TestDueScheduleIsNotLostWhenAttemptsOverlap(t *testing.T) {
	for round := 0; round < 60; round++ {
		h := newHarness(t, nil)
		h.seed(20)
		if err := h.controller.SetChannel(demo.Channel); err != nil {
			t.Fatal(err)
		}
		if err := h.service.updateSettings(func(settings *coreapp.Settings) {
			settings.APIID = 42
			settings.ScheduledStartUnix = time.Now().Add(-time.Second).Unix()
		}); err != nil {
			t.Fatal(err)
		}
		h.service.Start()
		close(h.client(0).ready)
		h.eventually(fmt.Sprintf("round %d: scheduled start", round), func() bool {
			_, set, _ := h.service.scheduler.State()
			return !set
		})
		h.service.Shutdown(true)
	}
}

type albumFakeClient struct {
	*fakeClient
	stage func(context.Context, tgtransport.UploadRequest, func(model.Progress)) (model.StagedMedia, error)
	send  func(context.Context, model.Channel, []tgtransport.AlbumItem) ([]int, error)
}

func (c *albumFakeClient) StageVideo(ctx context.Context, req tgtransport.UploadRequest, progress func(model.Progress)) (model.StagedMedia, error) {
	if c.stage != nil {
		return c.stage(ctx, req, progress)
	}
	return model.StagedMedia{DocumentID: req.RandomID, AccessHash: 1}, nil
}

func (c *albumFakeClient) SendAlbum(ctx context.Context, ch model.Channel, items []tgtransport.AlbumItem) ([]int, error) {
	if c.send != nil {
		return c.send(ctx, ch, items)
	}
	ids := make([]int, len(items))
	for i := range items {
		ids[i] = 100 + i
	}
	return ids, nil
}

func TestAddCandidatesMergeAndJobViews(t *testing.T) {
	t.Run("merge splits at MaxAlbumSize and skips oversize", func(t *testing.T) {
		h := newHarness(t, nil)
		h.connect()
		// demo.MaxUploadBytes is 2000 MiB; write 11 normal + 1 oversize sparse MP4.
		samples := make([]demo.Sample, 12)
		for i := 0; i < 11; i++ {
			samples[i] = demo.Sample{Name: fmt.Sprintf("clip-%02d.mp4", i+1), Size: 4096}
		}
		samples[11] = demo.Sample{Name: "clip-12-oversize.mp4", Size: demo.MaxUploadBytes + 1024}
		folder := filepath.Join(h.root, "merge-batch")
		if err := demo.WriteSamples(folder, samples); err != nil {
			t.Fatal(err)
		}
		scan, err := h.service.ScanPaths([]string{folder})
		if err != nil {
			t.Fatal(err)
		}
		indexes := make([]int, len(scan.Candidates))
		for i := range indexes {
			indexes[i] = i
		}
		raw, err := h.call("addCandidates", map[string]any{
			"token":             scan.Token,
			"indexes":           indexes,
			"replaceDuplicates": false,
			"merge":             true,
		})
		if err != nil {
			t.Fatalf("Handle(addCandidates) error = %v", err)
		}
		msgMap := raw.(map[string]string)
		if msgMap["message"] != "已添加 12 个文件；合并为 1 条消息，另 1 个单独发送" {
			t.Fatalf("message = %q", msgMap["message"])
		}
		h.waitForSnapshot(12)

		initRaw, err := h.call("init", nil)
		if err != nil {
			t.Fatal(err)
		}
		initView := initRaw.(InitView)
		views := initView.Jobs.Upsert
		if len(views) != 12 {
			t.Fatalf("init returned %d views, want 12", len(views))
		}
		for i := 0; i < 10; i++ {
			if views[i].GroupID == "" || views[i].GroupID != views[0].GroupID {
				t.Fatalf("view %d GroupID = %q, want %q", i, views[i].GroupID, views[0].GroupID)
			}
		}
		if views[10].GroupID != "" {
			t.Fatalf("trailing 11th view GroupID = %q, want empty", views[10].GroupID)
		}
		if views[11].GroupID != "" || views[11].State != string(model.JobOversize) {
			t.Fatalf("oversize view = %+v", views[11])
		}
	})

	t.Run("JobView propagates Staged and clears it after SendAlbum", func(t *testing.T) {
		root := t.TempDir()
		paths := coreapp.Paths{
			Root:     root,
			Settings: filepath.Join(root, "settings.json"),
			Queue:    filepath.Join(root, "queue.json"),
			Session:  filepath.Join(root, "session.enc"),
		}
		controller := coreapp.NewController(queue.NewStore(paths.Queue), mover.New())
		if err := controller.Load(); err != nil {
			t.Fatal(err)
		}
		releaseSend := make(chan struct{})
		sending := make(chan struct{})
		var evMu sync.Mutex
		var events []emitted
		svc, err := New(Options{
			Controller: controller,
			Paths:      paths,
			Secrets:    demo.NewSecrets(),
			Host:       &fakeHost{},
			NewClient: func(cfg tgtransport.Config, _ tgtransport.Events) (Client, error) {
				fc := newFakeClient(cfg)
				close(fc.ready)
				return &albumFakeClient{
					fakeClient: fc,
					send: func(ctx context.Context, _ model.Channel, items []tgtransport.AlbumItem) ([]int, error) {
						close(sending)
						<-releaseSend
						return []int{501, 502}, nil
					},
				}, nil
			},
			PreventSleep: func() (platform.SleepGuard, error) { return noSleep{}, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { svc.Shutdown(true) })
		svc.SetEmitter(func(name string, payload any) {
			evMu.Lock()
			events = append(events, emitted{name, payload})
			evMu.Unlock()
		})
		if err := svc.updateSettings(func(settings *coreapp.Settings) { settings.APIID = 42 }); err != nil {
			t.Fatal(err)
		}
		svc.Start()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && svc.State().Connection.Status != "connected" {
			time.Sleep(5 * time.Millisecond)
		}
		if svc.State().Connection.Status != "connected" {
			t.Fatalf("connection status = %q", svc.State().Connection.Status)
		}
		if err := controller.SetChannel(demo.Channel); err != nil {
			t.Fatal(err)
		}

		folder := filepath.Join(root, "two-videos")
		if err := demo.WriteSamples(folder, []demo.Sample{
			{Name: "a.mp4", Size: 4096},
			{Name: "b.mp4", Size: 4096},
		}); err != nil {
			t.Fatal(err)
		}
		scan, err := svc.ScanPaths([]string{folder})
		if err != nil {
			t.Fatal(err)
		}
		msg, err := svc.AddCandidates(scan.Token, []int{0, 1}, false, true, 10, "photo", "convert")
		if err != nil {
			t.Fatal(err)
		}
		if msg != "已添加 2 个文件；合并为 1 条消息" {
			t.Fatalf("message = %q", msg)
		}
		if _, err := svc.Handle("init", nil); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			svc.mu.Lock()
			ready := svc.stats.Runnable && svc.snapshot.Channel.ID != 0 && len(svc.snapshot.Jobs) == 2
			svc.mu.Unlock()
			if ready {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := svc.StartUploads(); err != nil {
			t.Fatal(err)
		}
		<-sending

		seenStaged := false
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !seenStaged {
			evMu.Lock()
			for _, ev := range events {
				if ev.name != "jobs" {
					continue
				}
				delta, ok := ev.payload.(*JobsDelta)
				if !ok {
					continue
				}
				for _, v := range delta.Upsert {
					if v.Staged && v.GroupID != "" {
						seenStaged = true
					}
				}
			}
			evMu.Unlock()
			if !seenStaged {
				time.Sleep(5 * time.Millisecond)
			}
		}
		if !seenStaged {
			t.Fatal("timed out waiting for Staged=true in JobView delta")
		}

		close(releaseSend)
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap := controller.Snapshot()
			if !snap.Running && snap.Jobs[0].State == model.JobSent && snap.Jobs[1].State == model.JobSent {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		initRaw, err := svc.Handle("init", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range initRaw.(InitView).Jobs.Upsert {
			if v.Staged {
				t.Fatalf("sent view still marked Staged: %+v", v)
			}
		}
	})
}

func TestReorderJobsAndSetCaptionsRPC(t *testing.T) {
	h := newHarness(t, nil)
	jobs := h.seed(3)
	h.connect()
	h.waitForSnapshot(3)

	// Reorder last job to top via JSON RPC.
	if _, err := h.call("reorderJobs", map[string]any{
		"ids":    []string{jobs[2].ID},
		"action": "top",
	}); err != nil {
		t.Fatalf("Handle(reorderJobs) error = %v", err)
	}
	h.eventually("reordered snapshot", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return len(h.service.snapshot.Jobs) == 3 && h.service.snapshot.Jobs[0].ID == jobs[2].ID
	})

	initRaw, err := h.call("init", nil)
	if err != nil {
		t.Fatal(err)
	}
	order := initRaw.(InitView).Jobs.Order
	if len(order) != 3 || order[0] != jobs[2].ID {
		t.Fatalf("init order = %v, want first %s", order, jobs[2].ID)
	}

	// Set custom captions via JSON RPC (and verify over-limit validation error).
	tooLong := make([]byte, model.MaxCaptionUTF16+1)
	for i := range tooLong {
		tooLong[i] = 'a'
	}
	if _, err := h.call("setCaptions", map[string]any{
		"edits": []map[string]any{
			{"id": jobs[2].ID, "custom": true, "caption": string(tooLong)},
		},
	}); err == nil {
		t.Fatal("expected error for over-limit caption")
	}

	res, err := h.call("setCaptions", map[string]any{
		"edits": []map[string]any{
			{"id": jobs[2].ID, "custom": true, "caption": "新标题"},
			{"id": jobs[0].ID, "custom": true, "caption": ""},
		},
	})
	if err != nil {
		t.Fatalf("Handle(setCaptions) error = %v", err)
	}
	if res.(map[string]string)["message"] != "已更新 Caption" {
		t.Fatalf("message = %v", res)
	}
	h.eventually("caption views updated", func() bool {
		h.service.mu.Lock()
		defer h.service.mu.Unlock()
		return h.service.snapshot.Jobs[0].CaptionCustom && h.service.snapshot.Jobs[1].CaptionCustom
	})
	initAfter, err := h.call("init", nil)
	if err != nil {
		t.Fatal(err)
	}
	viewsByID := make(map[string]JobView)
	for _, v := range initAfter.(InitView).Jobs.Upsert {
		viewsByID[v.ID] = v
	}
	if !viewsByID[jobs[2].ID].CaptionCustom || viewsByID[jobs[2].ID].CustomCaption != "新标题" {
		t.Fatalf("job 2 view = %+v", viewsByID[jobs[2].ID])
	}
	if !viewsByID[jobs[0].ID].CaptionCustom || viewsByID[jobs[0].ID].CustomCaption != "" {
		t.Fatalf("job 0 view = %+v", viewsByID[jobs[0].ID])
	}
}

func TestLogsAndFlexibleMoveRPC(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	if err := h.controller.SetChannel(demo.Channel); err != nil {
		t.Fatal(err)
	}

	// Make job[0] uploadable and job[1] failed so we can verify both log panel & moveJobs.
	dir := t.TempDir()
	path0 := filepath.Join(dir, "ok.mp4")
	path1 := filepath.Join(dir, "fail.mp4")
	if err := demo.WriteSamples(dir, []demo.Sample{
		{Name: "ok.mp4", Size: 64 * 1024},
		{Name: "fail.mp4", Size: 64 * 1024},
	}); err != nil {
		t.Fatal(err)
	}
	info0, _ := os.Stat(path0)
	info1, _ := os.Stat(path1)
	if _, err := h.controller.AddJobs([]model.Job{
		{ID: "ok-1", Name: "ok.mp4", Path: path0, Size: info0.Size(), ModTime: info0.ModTime(), State: model.JobQueued, RandomID: 9101},
		{ID: "fail-1", Name: "fail.mp4", Path: path1, Size: info1.Size(), ModTime: info1.ModTime(), State: model.JobQueued, RandomID: 9102},
	}); err != nil {
		t.Fatal(err)
	}
	h.waitForSnapshot(2)

	h.client(0).upload = func(ctx context.Context, req tgtransport.UploadRequest, _ func(model.Progress)) (int, error) {
		time.Sleep(15 * time.Millisecond)
		if req.RandomID == 9102 {
			return 0, errors.New("simulated permanent failure")
		}
		if err := req.BeforeSend(); err != nil {
			return 0, err
		}
		return 777, nil
	}

	if _, err := h.call("start", nil); err != nil {
		t.Fatalf("Handle(start) error = %v", err)
	}
	h.eventually("ok-1 sent, fail-1 failed, and logs populated", func() bool {
		snap := h.controller.Snapshot()
		return !snap.Running &&
			snap.Jobs[0].State == model.JobSent &&
			snap.Jobs[1].State == model.JobFailed &&
			len(h.service.LogsSnapshot()) >= 3
	})

	// init returns both job completion stats and logs.
	initRaw, err := h.call("init", nil)
	if err != nil {
		t.Fatal(err)
	}
	initView := initRaw.(InitView)
	if len(initView.Logs) < 2 {
		t.Fatalf("initView.Logs = %d, want >= 2", len(initView.Logs))
	}
	var okView JobView
	for _, v := range initView.Jobs.Upsert {
		if v.ID == "ok-1" {
			okView = v
		}
	}
	if okView.CompletedAt == 0 || okView.UploadElapsedMs <= 0 || okView.AvgSpeed <= 0 {
		t.Fatalf("okView missing stats: %+v", okView)
	}

	// moveJobs on "failed" moves fail-1 to chosen destination.
	dest := t.TempDir()
	h.host.folder = dest
	if _, err := h.call("moveJobs", map[string]any{"mode": "failed"}); err != nil {
		t.Fatalf("Handle(moveJobs) error = %v", err)
	}
	h.eventually("fail-1 moved", func() bool {
		snap := h.controller.Snapshot()
		return snap.Jobs[1].State == model.JobMoved &&
			snap.Jobs[1].Path == filepath.Join(dest, "fail.mp4") &&
			!h.service.State().Move.Active
	})

	// deleteLog removes a single log entry.
	beforeCount := len(h.service.LogsSnapshot())
	firstID := h.service.LogsSnapshot()[0].ID
	if _, err := h.call("deleteLog", map[string]any{"id": firstID}); err != nil {
		t.Fatalf("Handle(deleteLog) error = %v", err)
	}
	if got := len(h.service.LogsSnapshot()); got != beforeCount-1 {
		t.Fatalf("LogsSnapshot len = %d, want %d", got, beforeCount-1)
	}

	// setPersistLogs(false) flips SettingsView.PersistLogs and prune removes removed job's logs.
	if _, err := h.call("setPersistLogs", map[string]any{"enabled": false}); err != nil {
		t.Fatalf("Handle(setPersistLogs) error = %v", err)
	}
	stateAfter := h.service.State()
	if stateAfter.Settings.PersistLogs {
		t.Fatal("PersistLogs = true, want false")
	}
	if _, err := h.call("removeJobs", map[string]any{"ids": []string{"ok-1"}}); err != nil {
		t.Fatalf("Handle(removeJobs) error = %v", err)
	}
	for _, entry := range h.service.LogsSnapshot() {
		if entry.JobID == "ok-1" {
			t.Fatalf("log for removed job ok-1 was not pruned in memory-only mode: %+v", entry)
		}
	}

	// clearLogs deletes both memory logs and disk app.log.
	logDir := filepath.Join(h.root, "logs")
	_ = os.MkdirAll(logDir, 0o700)
	_ = os.WriteFile(filepath.Join(logDir, "app.log"), []byte("{}\n"), 0o600)
	if _, err := h.call("clearLogs", nil); err != nil {
		t.Fatalf("Handle(clearLogs) error = %v", err)
	}
	if len(h.service.LogsSnapshot()) != 0 {
		t.Fatalf("LogsSnapshot not empty after clearLogs: %+v", h.service.LogsSnapshot())
	}
	if _, err := os.Stat(filepath.Join(logDir, "app.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app.log still exists after clearLogs: err=%v", err)
	}
}

func TestConnectionTimeoutManualAndAutomatic(t *testing.T) {
	t.Run("manual save timeout reports error with last transport error", func(t *testing.T) {
		root := t.TempDir()
		paths := coreapp.Paths{
			Root:     root,
			Settings: filepath.Join(root, "settings.json"),
			Queue:    filepath.Join(root, "queue.json"),
			Session:  filepath.Join(root, "session.enc"),
		}
		controller := coreapp.NewController(queue.NewStore(paths.Queue), mover.New())
		if err := controller.Load(); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var events []emitted
		svc, err := New(Options{
			Controller:     controller,
			Paths:          paths,
			Secrets:        demo.NewSecrets(),
			Host:           &fakeHost{},
			ConnectTimeout: 100 * time.Millisecond,
			NewClient: func(config tgtransport.Config, ev tgtransport.Events) (Client, error) {
				client := newFakeClient(config)
				client.onRun = func() {
					if ev.OnConnectionError != nil {
						ev.OnConnectionError(errors.New("socks5 connect refused"))
					}
				}
				return client, nil
			},
			PreventSleep: func() (platform.SleepGuard, error) { return noSleep{}, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Shutdown(true)
		svc.SetEmitter(func(name string, payload any) {
			mu.Lock()
			events = append(events, emitted{name, payload})
			mu.Unlock()
		})

		if err := svc.SaveConnection(ConnectionInput{
			APIID:        42,
			ProxyEnabled: true,
			ProxyAddress: "127.0.0.1:1080",
		}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if svc.State().Connection.Status == "error" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		conn := svc.State().Connection
		if conn.Status != "error" {
			t.Fatalf("status = %q, want error", conn.Status)
		}
		if !contains(conn.Message, "连接 Telegram 超时") || !contains(conn.Message, "socks5 connect refused") {
			t.Fatalf("unexpected timeout message: %q", conn.Message)
		}
		mu.Lock()
		sawToast := false
		for _, ev := range events {
			if ev.name == "toast" {
				sawToast = true
			}
		}
		mu.Unlock()
		if !sawToast {
			t.Fatal("expected an error toast on manual connection timeout")
		}
	})

	t.Run("automatic startup timeout schedules retry with message", func(t *testing.T) {
		root := t.TempDir()
		paths := coreapp.Paths{
			Root:     root,
			Settings: filepath.Join(root, "settings.json"),
			Queue:    filepath.Join(root, "queue.json"),
			Session:  filepath.Join(root, "session.enc"),
		}
		controller := coreapp.NewController(queue.NewStore(paths.Queue), mover.New())
		if err := controller.Load(); err != nil {
			t.Fatal(err)
		}
		svc, err := New(Options{
			Controller:     controller,
			Paths:          paths,
			Secrets:        demo.NewSecrets(),
			Host:           &fakeHost{},
			ConnectTimeout: 60 * time.Millisecond,
			NewClient: func(config tgtransport.Config, _ tgtransport.Events) (Client, error) {
				return newFakeClient(config), nil
			},
			PreventSleep: func() (platform.SleepGuard, error) { return noSleep{}, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Shutdown(true)
		if err := svc.updateSettings(func(settings *coreapp.Settings) { settings.APIID = 42 }); err != nil {
			t.Fatal(err)
		}
		svc.Start()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if svc.State().Connection.Status == "retrying" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		conn := svc.State().Connection
		if conn.Status != "retrying" || conn.RetryAt == 0 || !contains(conn.Message, "连接 Telegram 超时") {
			t.Fatalf("unexpected retrying view: %+v", conn)
		}
	})
}

func TestSaveConnectionAndDisconnectWhileConnecting(t *testing.T) {
	h := newHarness(t, nil)
	h.saveCredentials(42)
	h.service.Start()
	first := h.client(0)
	h.eventually("connecting", func() bool { return h.status() == "connecting" })

	// Replacing proxy while connecting immediately cancels first client and applies new settings.
	if err := h.service.SaveConnection(ConnectionInput{
		APIID:        42,
		ProxyEnabled: true,
		ProxyAddress: "socks5://127.0.0.1:7890/",
	}); err != nil {
		t.Fatal(err)
	}
	second := h.client(1)
	if second == first || second.config.Proxy == nil || second.config.Proxy.Address != "127.0.0.1:7890" {
		t.Fatalf("replacement client proxy mismatch: %+v", second.config.Proxy)
	}

	// Disconnect cancels the hung connecting attempt cleanly.
	if _, err := h.call("disconnect", nil); err != nil {
		t.Fatalf("disconnect error = %v", err)
	}
	h.eventually("disconnected", func() bool { return h.status() == "disconnected" })

	// Reconnect starts a fresh attempt and connects.
	if _, err := h.call("reconnect", nil); err != nil {
		t.Fatalf("reconnect error = %v", err)
	}
	third := h.client(2)
	close(third.ready)
	h.eventually("connected after reconnect", func() bool { return h.status() == "connected" })
}

func TestSaveConnectionValidationAndProxyPasswordClear(t *testing.T) {
	h := newHarness(t, nil)
	badToken := "not-a-valid-token"
	if err := h.service.SaveConnection(ConnectionInput{APIID: 42, BotToken: &badToken}); err == nil {
		t.Fatal("invalid bot token must be rejected")
	}
	if err := h.service.SaveConnection(ConnectionInput{APIID: 42, ProxyEnabled: true, ProxyAddress: "http://127.0.0.1:7890"}); err == nil {
		t.Fatal("http proxy URL must be rejected")
	}
	// Disabling proxy must succeed even when proxyAddress is empty/invalid.
	pass := "secret-pass"
	if err := h.service.SaveConnection(ConnectionInput{
		APIID:         42,
		ProxyEnabled:  true,
		ProxyAddress:  "127.0.0.1:1080",
		ProxyUsername: "u",
		ProxyPassword: &pass,
	}); err != nil {
		t.Fatal(err)
	}
	if !h.service.State().Settings.HasProxyPassword {
		t.Fatal("expected HasProxyPassword = true")
	}
	c0 := h.client(0)
	close(c0.ready)
	h.eventually("connected", func() bool { return h.status() == "connected" })

	empty := ""
	if err := h.service.SaveConnection(ConnectionInput{
		APIID:         42,
		ProxyEnabled:  false,
		ProxyAddress:  "bad-old-address",
		ProxyPassword: &empty,
	}); err != nil {
		t.Fatalf("disabling proxy and clearing password should succeed, got %v", err)
	}
	if h.service.State().Settings.HasProxyPassword {
		t.Fatal("expected HasProxyPassword = false after clearing")
	}
	if h.service.State().Settings.ProxyEnabled {
		t.Fatal("expected ProxyEnabled = false")
	}
}

func TestParseDiskLogMessageAlbumAndAttemptErrors(t *testing.T) {
	ts := "2026-12-27T16:18:15Z"
	if _, ok := parseDiskLogMessage(ts, `album_send_end group=g1 name="a.mp4" count=10 success=true elapsed=1s`); ok {
		t.Fatal("successful album_send_end must not emit error entry")
	}
	entry, ok := parseDiskLogMessage(ts, `album_send_end group=g1 name="a.mp4" count=10 success=false elapsed=1.2s rpc_code=400 rpc_type="MEDIA_EMPTY" outcome_unknown=false error="rpcDoRequest: 400 MEDIA_EMPTY"`)
	if !ok || entry.Kind != "error" || entry.Name != "a.mp4" || !contains(entry.Summary, "MEDIA_EMPTY") {
		t.Fatalf("unexpected album_send_end entry: ok=%t entry=%+v", ok, entry)
	}
	unknown, ok := parseDiskLogMessage(ts, `album_send_end group=g2 name="b.mp4" count=3 success=false elapsed=2s outcome_unknown=true error="timeout"`)
	if !ok || unknown.Kind != "warn" || unknown.Name != "b.mp4" || !contains(unknown.Summary, "不确定") {
		t.Fatalf("unexpected unknown album_send_end entry: ok=%t entry=%+v", ok, unknown)
	}
	attempt, ok := parseDiskLogMessage(ts, `job_attempt_end id=j1 name="clip.mp4" success=false elapsed=5s error_type=*errors.errorString cancelled=false outcome_unknown=false error="connection reset"`)
	if !ok || attempt.Kind != "error" || attempt.Name != "clip.mp4" || !contains(attempt.Summary, "connection reset") {
		t.Fatalf("unexpected job_attempt_end entry: ok=%t entry=%+v", ok, attempt)
	}
}

func TestJobViewForwardsNoteDuringUploading(t *testing.T) {
	view := jobView(model.Job{ID: "j1", State: model.JobUploading, Note: "正在补传 42%"}, false)
	if view.Note != "正在补传 42%" {
		t.Fatalf("jobView.Note = %q, want 正在补传 42%%", view.Note)
	}
}

func TestPostDropReconnectWatchdogTriggersRetry(t *testing.T) {
	for _, state := range []tgtransport.ConnectionState{tgtransport.StateDisconnected, tgtransport.StateConnecting} {
		t.Run(string(state), func(t *testing.T) {
			root := t.TempDir()
			paths := coreapp.Paths{
				Root:     root,
				Settings: filepath.Join(root, "settings.json"),
				Queue:    filepath.Join(root, "queue.json"),
				Session:  filepath.Join(root, "session.enc"),
			}
			controller := coreapp.NewController(queue.NewStore(paths.Queue), mover.New())
			if err := controller.Load(); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var events tgtransport.Events
			var client *fakeClient
			svc, err := New(Options{
				Controller:     controller,
				Paths:          paths,
				Secrets:        demo.NewSecrets(),
				Host:           &fakeHost{},
				ConnectTimeout: 60 * time.Millisecond,
				NewClient: func(config tgtransport.Config, ev tgtransport.Events) (Client, error) {
					mu.Lock()
					events = ev
					client = newFakeClient(config)
					c := client
					mu.Unlock()
					return c, nil
				},
				PreventSleep: func() (platform.SleepGuard, error) { return noSleep{}, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Shutdown(true)
			if err := svc.updateSettings(func(settings *coreapp.Settings) { settings.APIID = 42 }); err != nil {
				t.Fatal(err)
			}
			svc.Start()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				mu.Lock()
				c := client
				mu.Unlock()
				if c != nil {
					close(c.ready)
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			for time.Now().Before(deadline) && svc.State().Connection.Status != "connected" {
				time.Sleep(5 * time.Millisecond)
			}
			if svc.State().Connection.Status != "connected" {
				t.Fatalf("status = %q, want connected", svc.State().Connection.Status)
			}
			mu.Lock()
			onState := events.OnConnectionState
			mu.Unlock()
			onState(state)

			for time.Now().Before(deadline) && svc.State().Connection.Status != "retrying" {
				time.Sleep(5 * time.Millisecond)
			}
			conn := svc.State().Connection
			if conn.Status != "retrying" || !contains(conn.Message, "重连超时") {
				t.Fatalf("expected retrying after %s watchdog timeout, got %+v", state, conn)
			}
		})
	}
}

func TestAddCandidatesSkipsDuplicateRestrictedImageCounts(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	folder := filepath.Join(h.root, "dup-restricted")
	if err := demo.WriteSamples(folder, []demo.Sample{{Name: "cover.png", Size: 1024}, {Name: "fresh.jpg", Size: 1024}}); err != nil {
		t.Fatal(err)
	}
	// Replace cover.png with a corrupt/unsupported image payload so it is marked ConvertUnsupported.
	corruptPath := filepath.Join(folder, "cover.png")
	if err := os.WriteFile(corruptPath, []byte("not-a-valid-png"), 0o600); err != nil {
		t.Fatal(err)
	}

	// First scan & add cover.png as document.
	scan1, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	coverIdx := -1
	for i, c := range scan1.Candidates {
		if c.Name == "cover.png" {
			coverIdx = i
			break
		}
	}
	if coverIdx < 0 {
		t.Fatal("cover.png not found in scan")
	}
	if _, err := h.service.AddCandidates(scan1.Token, []int{coverIdx}, false, false, 10, "photo", "convert"); err != nil {
		t.Fatalf("initial AddCandidates: %v", err)
	}
	h.waitForSnapshot(1)

	// Second scan & pick both files with replaceDuplicates=false.
	scan2, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := h.service.AddCandidates(scan2.Token, []int{0, 1}, false, false, 10, "photo", "convert")
	if err != nil {
		t.Fatalf("second AddCandidates: %v", err)
	}
	if contains(msg, "改以原图文件发送") || contains(msg, "跳过受限图片") {
		t.Fatalf("duplicate restricted image leaked into counts: %q", msg)
	}

	// Empty selection keeps scan token alive so user can retry.
	scan3, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.AddCandidates(scan3.Token, nil, false, false, 10, "photo", "convert"); err == nil {
		t.Fatal("expected error on empty selection")
	}
	h.service.mu.Lock()
	kept := h.service.scan != nil && h.service.scan.token == scan3.Token
	h.service.mu.Unlock()
	if !kept {
		t.Fatal("expected scan token to remain valid after zero-selection error")
	}
}

func TestGetThumbnailsPositiveAndNegativeCache(t *testing.T) {
	h := newHarness(t, nil)
	h.service.Start()
	folder := filepath.Join(h.root, "thumbs")
	if err := demo.WriteSamples(folder, []demo.Sample{{Name: "ok.jpg", Size: 1024}, {Name: "corrupt_after_scan.jpg", Size: 1024}, {Name: "bad.jpg", Size: 1024}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "bad.jpg"), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.AddCandidates(scan.Token, []int{0, 1, 2}, false, false, 10, "photo", "document"); err != nil {
		t.Fatal(err)
	}
	h.waitForSnapshot(3)

	// Corrupt the second image after scanning so it enters the decoder path
	// and exercises permanent negative caching on decode failure.
	corruptPath := filepath.Join(folder, "corrupt_after_scan.jpg")
	if info, statErr := os.Stat(corruptPath); statErr == nil {
		if err := os.WriteFile(corruptPath, []byte("broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(corruptPath, info.ModTime(), info.ModTime())
	}

	snap := h.controller.Snapshot()
	var okID, corruptID, badID string
	for _, j := range snap.Jobs {
		switch j.Name {
		case "ok.jpg":
			okID = j.ID
		case "corrupt_after_scan.jpg":
			corruptID = j.ID
		case "bad.jpg":
			badID = j.ID
		}
	}
	res := h.service.GetThumbnails([]string{okID, corruptID, badID, "non-existent"}, "", nil)
	if !contains(res[okID], "data:image/jpeg;base64,") {
		t.Fatalf("expected JPEG data URL for ok.jpg, got %q", res[okID])
	}
	if _, exists := res[corruptID]; exists {
		t.Fatalf("expected corrupt_after_scan.jpg omitted from result, got %q", res[corruptID])
	}
	if _, exists := res[badID]; exists {
		t.Fatalf("expected bad.jpg omitted from result, got %q", res[badID])
	}
	if _, exists := res["non-existent"]; exists {
		t.Fatal("unexpected thumbnail for non-existent job id")
	}
	// Verify permanent decode failure is negatively cached while scan-flagged
	// undecodable bad.jpg is skipped without decoding.
	h.service.mu.Lock()
	negCached := false
	for k, v := range h.service.thumbCache {
		if contains(k, "corrupt_after_scan.jpg") && v == "" {
			negCached = true
		}
	}
	h.service.mu.Unlock()
	if !negCached {
		t.Fatal("expected failed thumbnail to be negatively cached")
	}
}

func TestAddCandidatesSkipRestrictedDoesNotRemoveExisting(t *testing.T) {
	h := newHarness(t, nil)
	h.service.Start()
	folder := filepath.Join(h.root, "skip-dup")
	if err := demo.WriteSamples(folder, []demo.Sample{{Name: "a_ok.jpg", Size: 1024}, {Name: "b_bad.jpg", Size: 1024}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "b_bad.jpg"), []byte("not-an-image"), 0o600); err != nil {
		t.Fatal(err)
	}
	scan1, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.AddCandidates(scan1.Token, []int{0, 1}, false, false, 10, "document", "convert"); err != nil {
		t.Fatal(err)
	}
	h.waitForSnapshot(2)

	scan2, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.AddCandidates(scan2.Token, []int{0, 1}, true, false, 10, "photo", "skip"); err != nil {
		t.Fatal(err)
	}
	// The restricted duplicate b_bad.jpg was skipped, so its existing queue row must survive.
	h.waitForSnapshot(2)
	names := make(map[string]bool)
	for _, j := range h.controller.Snapshot().Jobs {
		names[j.Name] = true
	}
	if !names["a_ok.jpg"] || !names["b_bad.jpg"] {
		t.Fatalf("expected both existing jobs preserved, got %+v", names)
	}
}

func TestAddCandidatesAppliesLiveMaxUploadBytes(t *testing.T) {
	h := newHarness(t, nil)
	h.service.Start()
	folder := filepath.Join(h.root, "offline-limit")
	if err := demo.WriteSamples(folder, []demo.Sample{{Name: "big.mp4", Size: 4096}}); err != nil {
		t.Fatal(err)
	}
	// Scan while disconnected (maxBytes == 0).
	scan, err := h.service.ScanPaths([]string{folder})
	if err != nil {
		t.Fatal(err)
	}
	if scan.Candidates[0].Oversize {
		t.Fatal("expected not oversize while disconnected")
	}
	// Connect before confirming AddCandidates with a smaller limit.
	h.service.mu.Lock()
	h.service.connected = true
	h.service.identity.MaxUploadBytes = 1024
	h.service.mu.Unlock()
	if _, err := h.service.AddCandidates(scan.Token, []int{0}, false, false, 10, "photo", "convert"); err != nil {
		t.Fatal(err)
	}
	h.waitForSnapshot(1)
	if got := h.controller.Snapshot().Jobs[0].State; got != model.JobOversize {
		t.Fatalf("expected oversize after live limit check, got %s", got)
	}
}

func TestPruneLogsForRemovedJobsRaceSafe(t *testing.T) {
	h := newHarness(t, nil)
	h.service.Start()
	h.service.mu.Lock()
	h.service.frontReady = true
	h.service.mu.Unlock()
	for i := 0; i < 20; i++ {
		h.service.appendLog(model.LogEntry{JobID: fmt.Sprintf("missing-%d", i), Kind: "sent", Summary: "done"})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			h.service.appendLog(model.LogEntry{JobID: "live", Kind: "sent", Summary: "ok"})
		}
	}()
	for i := 0; i < 20; i++ {
		h.service.pruneLogsForRemovedJobs()
	}
	<-done
}
