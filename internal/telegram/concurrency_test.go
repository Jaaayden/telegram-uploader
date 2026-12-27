package telegram

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/Jaaayden/telegram-uploader/internal/model"
)

func TestConcurrencyControllerAutoAdaptsAndBacksOff(t *testing.T) {
	now := time.Unix(1000, 0)
	var notified []int
	cc := newConcurrencyController(UploadConcurrencyAuto, nil, func(v int) {
		notified = append(notified, v)
	})
	cc.now = func() time.Time { return now }

	if got := cc.Effective(); got != DefaultAutoConcurrencyInitial {
		t.Fatalf("initial effective = %d, want %d", got, DefaultAutoConcurrencyInitial)
	}

	saturate := func(parts int, bytesPerPart int, rtt time.Duration, windowStep time.Duration) {
		for i := 0; i < parts; i++ {
			cc.mu.Lock()
			cc.winMaxInFlight = cc.target
			cc.mu.Unlock()
			now = now.Add(windowStep)
			cc.RecordPart(bytesPerPart, rtt)
		}
	}

	// First saturated window establishes baseline and probes up from 6 -> 8.
	saturate(8, uploadPartSize, 100*time.Millisecond, 300*time.Millisecond)
	if got := cc.Effective(); got != 8 {
		t.Fatalf("after baseline window effective = %d, want 8", got)
	}

	// >8% throughput gain with stable RTT probes up from 8 -> 10.
	saturate(10, uploadPartSize, 100*time.Millisecond, 220*time.Millisecond)
	if got := cc.Effective(); got != 10 {
		t.Fatalf("after scaling gain effective = %d, want 10", got)
	}

	// Plateauing throughput (no gain) steps back and locks at knee (8).
	saturate(10, uploadPartSize, 100*time.Millisecond, 240*time.Millisecond)
	if got := cc.Effective(); got != 8 {
		t.Fatalf("after plateau effective = %d, want 8 (knee lock)", got)
	}

	// During steady state before nextProbeAt, stays at 8.
	saturate(10, uploadPartSize, 100*time.Millisecond, 220*time.Millisecond)
	if got := cc.Effective(); got != 8 {
		t.Fatalf("during steady hold effective = %d, want 8", got)
	}

	// After periodic probe interval elapses (45s), probes up again 8 -> 10.
	now = now.Add(autoSteadyProbeWait + time.Second)
	saturate(10, uploadPartSize, 100*time.Millisecond, 300*time.Millisecond)
	if got := cc.Effective(); got != 10 {
		t.Fatalf("after periodic probe effective = %d, want 10", got)
	}

	// Backoff halves 10 -> 5, deduplicates burst within 2s, and enforces cooldown.
	cc.RecordBackoff("flood_wait")
	if got := cc.Effective(); got != 5 {
		t.Fatalf("after backoff effective = %d, want 5", got)
	}
	now = now.Add(500 * time.Millisecond)
	cc.RecordBackoff("flood_wait")
	if got := cc.Effective(); got != 5 {
		t.Fatalf("duplicate backoff inside dedup window changed effective to %d, want 5", got)
	}

	// Inside 25s cooldown, windows do not probe upward.
	saturate(8, uploadPartSize, 80*time.Millisecond, 300*time.Millisecond)
	if got := cc.Effective(); got != 5 {
		t.Fatalf("during cooldown effective = %d, want 5", got)
	}

	if len(notified) == 0 || notified[len(notified)-1] != 5 {
		t.Fatalf("notifications = %v, want trailing 5", notified)
	}
}

func TestConcurrencyControllerRateLimitCapAndManualMode(t *testing.T) {
	limiter := NewRateLimiter(512 << 10) // 0.5 MiB/s
	cc := newConcurrencyController(UploadConcurrencyAuto, limiter, nil)
	if got := cc.Effective(); got != 2 {
		t.Fatalf("effective under 0.5 MiB/s limit = %d, want 2", got)
	}

	limiter.SetLimit(0)
	if got := cc.Effective(); got != DefaultAutoConcurrencyInitial {
		t.Fatalf("effective after removing limit = %d, want %d", got, DefaultAutoConcurrencyInitial)
	}

	// Manual mode stays fixed despite backoff or part metrics.
	if got := cc.SetMode(UploadConcurrencyFast); got != UploadConcurrencyFast {
		t.Fatalf("SetMode(fast) = %d, want %d", got, UploadConcurrencyFast)
	}
	cc.RecordBackoff("flood_wait")
	if got := cc.Effective(); got != UploadConcurrencyFast {
		t.Fatalf("manual effective changed after backoff: %d", got)
	}
}

func TestConcurrencyControllerAcquireCancelDoesNotLeakSlots(t *testing.T) {
	cc := newConcurrencyController(UploadConcurrencyCompatibility, nil, nil)
	releases := make([]func(), 0, 4)
	for i := 0; i < 4; i++ {
		rel, err := cc.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, rel)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := cc.Acquire(ctx)
		errCh <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Acquire() = %v, want context.Canceled", err)
	}

	// Release all 4 and verify all 4 slots can be re-acquired immediately.
	for _, rel := range releases {
		rel()
	}
	for i := 0; i < 4; i++ {
		rel, err := cc.Acquire(context.Background())
		if err != nil {
			t.Fatalf("re-acquire %d failed: %v", i, err)
		}
		defer rel()
	}
}

type parallelSmallStore struct {
	mu        sync.Mutex
	parts     map[int64]map[int][]byte
	active    int
	maxActive int
	refuse    int
	delay     time.Duration
	started   chan struct{}
	release   <-chan struct{}
}

func (s *parallelSmallStore) UploadSaveFilePart(ctx context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
	s.mu.Lock()
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	s.mu.Unlock()
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			s.mu.Lock()
			s.active--
			s.mu.Unlock()
			return false, ctx.Err()
		}
	} else if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if s.refuse > 0 {
		s.refuse--
		return false, nil
	}
	if s.parts == nil {
		s.parts = map[int64]map[int][]byte{}
	}
	if s.parts[req.FileID] == nil {
		s.parts[req.FileID] = map[int][]byte{}
	}
	s.parts[req.FileID][req.FilePart] = append([]byte(nil), req.Bytes...)
	return true, nil
}

func (s *parallelSmallStore) UploadSaveBigFilePart(context.Context, *tg.UploadSaveBigFilePartRequest) (bool, error) {
	return false, errors.New("unexpected big file RPC for small upload")
}

func TestSmallFileUploadIsParallelAndVerifiesMD5(t *testing.T) {
	const partSize = 1024
	data := testPayload(6*partSize + 123)
	sum := md5.Sum(data)
	wantMD5 := hex.EncodeToString(sum[:])

	started := make(chan struct{}, 6)
	release := make(chan struct{})
	store := &parallelSmallStore{started: started, release: release}
	slots := newConcurrencyController(4, nil, nil)
	up := &resumableUpload{
		api:      store,
		file:     bytes.NewReader(data),
		name:     "small.mp4",
		size:     int64(len(data)),
		partSize: partSize,
		small:    true,
		slots:    slots,
	}

	type result struct {
		input tg.InputFileClass
		err   error
	}
	done := make(chan result, 1)
	go func() {
		input, _, err := up.run(context.Background(), ResumeToken{})
		done <- result{input: input, err: err}
	}()

	// Wait until 4 parts are simultaneously in flight (proves parallel small upload).
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for parallel small part %d", i)
		}
	}
	close(release)

	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	small, ok := res.input.(*tg.InputFile)
	if !ok {
		t.Fatalf("input type = %T, want *tg.InputFile", res.input)
	}
	if small.Parts != 7 || small.MD5Checksum != wantMD5 || small.Name != "small.mp4" {
		t.Fatalf("unexpected InputFile: %+v (want md5=%s)", small, wantMD5)
	}
	if store.maxActive != 4 {
		t.Fatalf("maxActive = %d, want 4", store.maxActive)
	}
	var assembled []byte
	for i := 0; i < small.Parts; i++ {
		assembled = append(assembled, store.parts[small.ID][i]...)
	}
	if !bytes.Equal(assembled, data) {
		t.Fatal("assembled small upload bytes mismatch")
	}
}

func TestSmallFileUploadBoundsFalseRetries(t *testing.T) {
	data := testPayload(1024)
	store := &parallelSmallStore{refuse: maxPartFalseRetries + 5}
	up := &resumableUpload{
		api:      store,
		file:     bytes.NewReader(data),
		name:     "reject.mp4",
		size:     int64(len(data)),
		partSize: 1024,
		small:    true,
		threads:  1,
	}
	if _, _, err := up.run(context.Background(), ResumeToken{}); err == nil {
		t.Fatal("expected error after exceeding maxPartFalseRetries")
	}
}

type mockInvoker struct {
	fn func(ctx context.Context, input bin.Encoder, output bin.Decoder) error
}

func (m mockInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return m.fn(ctx, input, output)
}

func TestChannelCacheAndInvalidation(t *testing.T) {
	var getChannelsCalls atomic.Int32
	invoker := mockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch input.(type) {
		case *tg.ChannelsGetChannelsRequest:
			getChannelsCalls.Add(1)
			ch := &tg.Channel{
				ID:         1234,
				AccessHash: 5678,
				Title:      "Test",
				Broadcast:  true,
			}
			ch.SetAdminRights(tg.ChatAdminRights{PostMessages: true})
			resp := output.(*tg.MessagesChatsBox)
			resp.Chats = &tg.MessagesChats{Chats: []tg.ChatClass{ch}}
			return nil
		default:
			return errors.New("unexpected RPC")
		}
	}}

	client := newOfflineClient(t)
	tgClient := tg.NewClient(invoker)
	client.api = tgClient
	client.peerManager = peers.Options{}.Build(tgClient)
	ch := model.Channel{ID: 1234, AccessHash: 5678}

	if _, err := client.validateChannelCached(context.Background(), ch); err != nil {
		t.Fatal(err)
	}
	afterFirst := getChannelsCalls.Load()
	if afterFirst == 0 {
		t.Fatal("expected initial validateChannelCached call to hit Telegram")
	}
	if _, err := client.validateChannelCached(context.Background(), ch); err != nil {
		t.Fatal(err)
	}
	if got := getChannelsCalls.Load(); got != afterFirst {
		t.Fatalf("second cached call made %d extra RPCs, want 0", got-afterFirst)
	}

	// Explicit ValidateChannel refreshes cache.
	client.startRequestLifecycle(context.Background())
	defer client.stopRequestLifecycle()
	if _, err := client.ValidateChannel(context.Background(), ch); err != nil {
		t.Fatal(err)
	}
	afterExplicit := getChannelsCalls.Load()
	if afterExplicit <= afterFirst {
		t.Fatalf("explicit ValidateChannel did not refresh cache: %d -> %d", afterFirst, afterExplicit)
	}

	// Invalidating on permission error forces fresh lookup.
	if !isChannelInvalidationError(tgerr.New(403, "CHAT_WRITE_FORBIDDEN")) {
		t.Fatal("CHAT_WRITE_FORBIDDEN must trigger channel cache invalidation")
	}
	client.invalidateChannelCache(ch.ID)
	if _, err := client.validateChannelCached(context.Background(), ch); err != nil {
		t.Fatal(err)
	}
	if got := getChannelsCalls.Load(); got <= afterExplicit {
		t.Fatalf("post-invalidation call did not refresh cache: %d -> %d", afterExplicit, got)
	}
}

func TestStageVideoSkipsSendSlotThrottle(t *testing.T) {
	client := newOfflineClient(t)
	client.lastSend = time.Now() // Just sent a channel message; throttleSend=true would wait ~1s.

	v := &uploadedVideo{ctx: context.Background(), request: UploadRequest{Channel: model.Channel{ID: 1}}}
	start := time.Now()
	_, err := submitUploaded(client, v, false, func() (int, error) { return 42, nil })
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("unthrottled submitUploaded took %v, expected no send-slot wait", elapsed)
	}
}

func TestPreuploadAndCommitPreparedVideo(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/tiny.mp4"
	payload := testPayload(2048)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	var saveCalls atomic.Int32
	var sendCalls atomic.Int32
	invoker := mockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsGetChannelsRequest:
			ch := &tg.Channel{
				ID:         99,
				AccessHash: 100,
				Title:      "Chan",
				Broadcast:  true,
			}
			ch.SetAdminRights(tg.ChatAdminRights{PostMessages: true})
			resp := output.(*tg.MessagesChatsBox)
			resp.Chats = &tg.MessagesChats{Chats: []tg.ChatClass{ch}}
			return nil
		case *tg.UploadSaveFilePartRequest:
			saveCalls.Add(1)
			output.(*tg.BoolBox).Bool = &tg.BoolTrue{}
			return nil
		case *tg.MessagesSendMediaRequest:
			sendCalls.Add(1)
			if req.Message != "fresh caption" {
				return errors.New("expected fresh caption on commit")
			}
			output.(*tg.UpdatesBox).Updates = &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateMessageID{ID: 777, RandomID: req.RandomID},
					&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 777}},
				},
			}
			return nil
		default:
			return errors.New("unexpected RPC")
		}
	}}

	client := newOfflineClient(t)
	tgClient := tg.NewClient(invoker)
	client.api = tgClient
	client.uploadAPI = tgClient
	client.peerManager = peers.Options{}.Build(tgClient)
	client.startRequestLifecycle(context.Background())
	defer client.stopRequestLifecycle()

	ch := model.Channel{ID: 99, AccessHash: 100}
	prepared, err := client.PreuploadVideo(context.Background(), UploadRequest{
		Channel:  ch,
		Path:     path,
		Name:     "tiny.mp4",
		RandomID: 555,
	}, nil)
	if err != nil {
		t.Fatalf("PreuploadVideo() error = %v", err)
	}
	if saveCalls.Load() != 1 || sendCalls.Load() != 0 {
		t.Fatalf("after preupload: saves=%d sends=%d, want 1/0", saveCalls.Load(), sendCalls.Load())
	}

	beforeSendCalled := false
	msgID, err := client.CommitPreparedVideo(context.Background(), prepared, UploadRequest{
		Channel:  ch,
		Path:     path,
		Name:     "tiny.mp4",
		Caption:  "fresh caption",
		RandomID: 555,
		BeforeSend: func() error {
			beforeSendCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("CommitPreparedVideo() error = %v", err)
	}
	if !beforeSendCalled || msgID != 777 || sendCalls.Load() != 1 {
		t.Fatalf("beforeSend=%t msgID=%d sends=%d, want true/777/1", beforeSendCalled, msgID, sendCalls.Load())
	}
}
