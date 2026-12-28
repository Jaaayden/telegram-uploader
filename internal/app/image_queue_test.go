package app

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/model"
)

func makeImageJob(t *testing.T, dir, name string, mode model.ImageSendMode, randomID int64) model.Job {
	t.Helper()
	path := filepath.Join(dir, name)
	img := image.NewNRGBA(image.Rect(0, 0, 32, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 32; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 12, G: 140, B: 230, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return model.Job{
		ID:            "job-" + name,
		Path:          path,
		Name:          name,
		Size:          info.Size(),
		ModTime:       info.ModTime(),
		State:         model.JobQueued,
		RandomID:      randomID,
		MediaKind:     model.MediaImage,
		ImageSendMode: mode,
	}
}

func TestCaptionFromFilenameStripsImageExtensions(t *testing.T) {
	cases := map[string]string{
		"clip.mp4":       "clip",
		"photo.JPG":      "photo",
		"pic.jpeg":       "pic",
		"shot.png":       "shot",
		"card.webp":      "card",
		"loop.gif":       "loop",
		"raw.bmp":        "raw",
		"scan.tiff":      "scan",
		"live.HEIC":      "live",
		"notes.txt":      "notes.txt",
		"a.b.c.png":      "a.b.c",
		"no_ext_present": "no_ext_present",
	}
	for in, want := range cases {
		if got := captionFromFilename(in); got != want {
			t.Errorf("captionFromFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAddMergedJobsWithSizeSplitsByAlbumClass(t *testing.T) {
	dir := t.TempDir()
	c := NewController(nil, nil)
	candidates := []model.Job{
		makeImageJob(t, dir, "01.png", model.ImageSendPhoto, 1),
		makeImageJob(t, dir, "02.png", model.ImageSendPhoto, 2),
		makeImageJob(t, dir, "03.png", model.ImageSendPhoto, 3),
		makeImageJob(t, dir, "04.png", model.ImageSendPhoto, 4),
		makeImageJob(t, dir, "05.png", model.ImageSendPhoto, 5),
		makeImageJob(t, dir, "06_raw.png", model.ImageSendDocument, 6),
		makeImageJob(t, dir, "07_raw.png", model.ImageSendDocument, 7),
		makeImageJob(t, dir, "08_raw.png", model.ImageSendDocument, 8),
	}
	res, err := c.AddMergedJobsWithSize(candidates, 4)
	if err != nil {
		t.Fatalf("AddMergedJobsWithSize: %v", err)
	}
	// Visual run (5 items) with size 4 => 1 group (4) + 1 single (1)
	// Document run (3 items) with size 4 => 1 group (3)
	if res.Added != 8 || res.Groups != 2 || res.Singles != 1 {
		t.Fatalf("unexpected AddResult: %+v", res)
	}
	snap := c.Snapshot()
	if snap.Jobs[0].GroupID == "" || snap.Jobs[0].GroupID != snap.Jobs[3].GroupID {
		t.Fatalf("expected first 4 visual jobs grouped together")
	}
	if snap.Jobs[4].GroupID != "" {
		t.Fatalf("expected trailing 5th visual job ungrouped, got %q", snap.Jobs[4].GroupID)
	}
	if snap.Jobs[5].GroupID == "" || snap.Jobs[5].GroupID == snap.Jobs[0].GroupID || snap.Jobs[5].GroupID != snap.Jobs[7].GroupID {
		t.Fatalf("expected document jobs in their own separate group")
	}
}

func TestGroupAndUngroupJobs(t *testing.T) {
	dir := t.TempDir()
	c := NewController(nil, nil)
	candidates := []model.Job{
		makeImageJob(t, dir, "a.png", model.ImageSendPhoto, 10),
		makeImageJob(t, dir, "b.png", model.ImageSendPhoto, 11),
		makeImageJob(t, dir, "c.png", model.ImageSendPhoto, 12),
		makeImageJob(t, dir, "d_doc.png", model.ImageSendDocument, 13),
	}
	if _, err := c.AddJobs(candidates); err != nil {
		t.Fatal(err)
	}

	// Mixing photo and document must fail.
	if _, err := c.GroupJobs([]string{"job-a.png", "job-d_doc.png"}); err == nil || !strings.Contains(err.Error(), "原图文件") {
		t.Fatalf("expected mixed-class error, got %v", err)
	}

	// Group a and c (non-adjacent); they should move contiguously to a's slot.
	n, err := c.GroupJobs([]string{"job-a.png", "job-c.png"})
	if err != nil || n != 2 {
		t.Fatalf("GroupJobs = (%d, %v)", n, err)
	}
	snap := c.Snapshot()
	if snap.Jobs[0].ID != "job-a.png" || snap.Jobs[1].ID != "job-c.png" || snap.Jobs[0].GroupID == "" || snap.Jobs[0].GroupID != snap.Jobs[1].GroupID {
		t.Fatalf("unexpected grouped order: %+v, %+v", snap.Jobs[0], snap.Jobs[1])
	}

	// Ungrouping one member dissolves the remaining single-member group.
	u, err := c.UngroupJobs([]string{"job-a.png"})
	if err != nil || u != 1 {
		t.Fatalf("UngroupJobs = (%d, %v)", u, err)
	}
	snap = c.Snapshot()
	for _, j := range snap.Jobs {
		if j.GroupID != "" {
			t.Fatalf("expected all groups dissolved, job %s still has %q", j.ID, j.GroupID)
		}
	}

	// >10 items rejected.
	many := make([]string, 11)
	for i := range many {
		many[i] = fmt.Sprintf("id-%d", i)
	}
	if _, err := c.GroupJobs(many); err == nil {
		t.Fatal("expected >10 error from GroupJobs")
	}
}

func TestShouldRestageInvalidAlbumMediaForPhoto(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-1 * time.Minute)
	old := now.Add(-stagedMediaLegacyRefreshAge - time.Second)

	freshPhoto := []model.Job{{
		MediaKind: model.MediaImage,
		Staged:    &model.StagedMedia{Kind: model.StagedPhoto, PhotoID: 1, StagedAt: &fresh},
	}}
	if shouldRestageInvalidAlbumMedia(freshPhoto, now) {
		t.Fatal("fresh staged photo must not trigger restage loop")
	}

	oldPhoto := []model.Job{{
		MediaKind: model.MediaImage,
		Staged:    &model.StagedMedia{Kind: model.StagedPhoto, PhotoID: 1, StagedAt: &old},
	}}
	if !shouldRestageInvalidAlbumMedia(oldPhoto, now) {
		t.Fatal("stale staged photo should allow restage")
	}
}

func TestGroupJobsCompactsSplitGroupAndRejectsFailed(t *testing.T) {
	dir := t.TempDir()
	c := NewController(nil, nil)
	j1 := makeImageJob(t, dir, "g1a.png", model.ImageSendPhoto, 21)
	j2 := makeImageJob(t, dir, "g1b.png", model.ImageSendPhoto, 22)
	j3 := makeImageJob(t, dir, "g1c.png", model.ImageSendPhoto, 23)
	j4 := makeImageJob(t, dir, "x.png", model.ImageSendPhoto, 24)
	j5 := makeImageJob(t, dir, "fail.png", model.ImageSendPhoto, 25)
	if _, err := c.AddJobs([]model.Job{j1, j2, j3, j4, j5}); err != nil {
		t.Fatal(err)
	}

	// Group g1a, g1b, g1c into one group.
	if _, err := c.GroupJobs([]string{j1.ID, j2.ID, j3.ID}); err != nil {
		t.Fatalf("initial GroupJobs: %v", err)
	}
	origGID := c.Snapshot().Jobs[0].GroupID

	// Re-group g1b + x -> new group at g1b's slot, remaining g1a & g1c must be compacted contiguously.
	if _, err := c.GroupJobs([]string{j2.ID, j4.ID}); err != nil {
		t.Fatalf("split GroupJobs: %v", err)
	}
	jobs := c.Snapshot().Jobs
	groupRanges := make(map[string][]int)
	for i, j := range jobs {
		if j.GroupID != "" {
			groupRanges[j.GroupID] = append(groupRanges[j.GroupID], i)
		}
	}
	if len(groupRanges[origGID]) != 2 {
		t.Fatalf("expected remaining orig group to have 2 members, got %v", groupRanges[origGID])
	}
	if groupRanges[origGID][1]-groupRanges[origGID][0] != 1 {
		t.Fatalf("remaining orig group is not contiguous: %v", groupRanges[origGID])
	}
	for gid, idxs := range groupRanges {
		if len(idxs) >= 2 && idxs[len(idxs)-1]-idxs[0] != len(idxs)-1 {
			t.Fatalf("group %s is not contiguous: %v", gid, idxs)
		}
	}

	// Failed job cannot be grouped.
	if err := c.failJob(j5.ID, fmt.Errorf("boom")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GroupJobs([]string{j4.ID, j5.ID}); err == nil || !strings.Contains(err.Error(), "待上传或已中断") {
		t.Fatalf("expected non-groupable error for failed job, got %v", err)
	}

	// Removing one member of a 2-member group dissolves the orphan group.
	if _, err := c.RemoveJobs([]string{j1.ID}); err != nil {
		t.Fatal(err)
	}
	for _, j := range c.Snapshot().Jobs {
		if j.ID == j3.ID && j.GroupID != "" {
			t.Fatalf("expected orphan member %s to have empty GroupID, got %q", j3.ID, j.GroupID)
		}
	}
}

func TestOpenVerifiedJobDocumentFallbackOnCorruptImage(t *testing.T) {
	dir := t.TempDir()
	corruptPath := filepath.Join(dir, "raw.heic")
	if err := os.WriteFile(corruptPath, []byte("not-a-valid-image-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	job := model.Job{
		ID:            "doc-corrupt",
		Path:          corruptPath,
		Name:          "raw.heic",
		Size:          info.Size(),
		ModTime:       info.ModTime(),
		State:         model.JobQueued,
		RandomID:      99,
		MediaKind:     model.MediaImage,
		ImageSendMode: model.ImageSendDocument,
	}
	input, err := openVerifiedJob(context.Background(), job)
	if err != nil {
		t.Fatalf("expected document mode best-effort fallback, got error: %v", err)
	}
	defer input.cleanup()
	if input.imageMeta.MIME != "image/heic" {
		t.Fatalf("expected fallback MIME image/heic, got %q", input.imageMeta.MIME)
	}

	// Empty file still fails in document mode.
	emptyPath := filepath.Join(dir, "empty.jpg")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	einfo, _ := os.Stat(emptyPath)
	emptyJob := model.Job{
		ID:            "doc-empty",
		Path:          emptyPath,
		Name:          "empty.jpg",
		Size:          einfo.Size(),
		ModTime:       einfo.ModTime(),
		State:         model.JobQueued,
		RandomID:      100,
		MediaKind:     model.MediaImage,
		ImageSendMode: model.ImageSendDocument,
	}
	if _, err := openVerifiedJob(context.Background(), emptyJob); err == nil {
		t.Fatal("expected empty document image to fail")
	}
}

func TestAuditControllerRegressions(t *testing.T) {
	t.Run("TruncateCaption handles invalid UTF-8 without panic", func(t *testing.T) {
		invalid := string([]byte{0xff, 0xfe, 'a', 'b', 'c', 0x80})
		got := TruncateCaption(invalid, 4)
		if got == "" {
			t.Fatal("expected non-empty truncated string")
		}
	})

	t.Run("Retry ungroups failed member when sibling is already sent", func(t *testing.T) {
		jobs, _ := fixtureJobs(t, []fixtureJob{
			{Name: "a.mp4", RandomID: 301, State: model.JobSent},
			{Name: "b.mp4", RandomID: 302, State: model.JobFailed},
		})
		jobs[0].GroupID = "grp-partial"
		jobs[1].GroupID = "grp-partial"
		c := newLoadedAlbumController(t, &memoryQueueStore{jobs: jobs, channel: testChannel()}, newFakeAlbumGateway())
		if err := c.Retry(jobs[1].ID); err != nil {
			t.Fatal(err)
		}
		got := c.Snapshot().Jobs[1]
		if got.State != model.JobQueued || got.GroupID != "" {
			t.Fatalf("expected retried failed sibling ungrouped and queued, got %+v", got)
		}
	})

	t.Run("preserveActiveProgressLocked keeps resume checkpoint fields", func(t *testing.T) {
		jobs, _ := fixtureJobs(t, []fixtureJob{{Name: "big.mp4", RandomID: 401, State: model.JobUploading}})
		c := newLoadedAlbumController(t, &memoryQueueStore{jobs: jobs, channel: testChannel()}, newFakeAlbumGateway())
		c.mu.Lock()
		c.activeID = jobs[0].ID
		now := c.jobs[0].ModTime
		c.jobs[0].Uploaded = 1024
		c.jobs[0].UploadFileID = 777
		c.jobs[0].UploadParts = 4
		c.jobs[0].UploadPartSize = 512 * 1024
		c.jobs[0].UploadPartsAt = &now
		c.jobs[0].Note = "补传 50%"
		candidate := cloneJobsForPersistence(c.jobs)
		candidate[0].Uploaded = 0
		candidate[0].UploadFileID = 0
		candidate[0].UploadParts = 0
		candidate[0].UploadPartSize = 0
		candidate[0].UploadPartsAt = nil
		candidate[0].Note = ""
		c.preserveActiveProgressLocked(candidate)
		c.mu.Unlock()
		if candidate[0].UploadFileID != 777 || candidate[0].UploadParts != 4 || candidate[0].Note != "补传 50%" {
			t.Fatalf("preserveActiveProgressLocked dropped resume fields: %+v", candidate[0])
		}
	})

	t.Run("ReorderJobs never splits group across pinned job and handles before-pinned", func(t *testing.T) {
		jobs, _ := fixtureJobs(t, []fixtureJob{
			{Name: "0-a.mp4", RandomID: 501},
			{Name: "1-sent.mp4", RandomID: 502, State: model.JobSent},
			{Name: "2-g1.mp4", RandomID: 503},
			{Name: "3-g2.mp4", RandomID: 504},
		})
		jobs[2].GroupID = "grp-keep"
		jobs[3].GroupID = "grp-keep"
		c := newLoadedAlbumController(t, &memoryQueueStore{jobs: jobs, channel: testChannel()}, newFakeAlbumGateway())
		// Moving grp-keep up across job-2 (Sent) would split it into [0] and [2]; must be refused as no-op.
		moved, err := c.ReorderJobs([]string{jobs[2].ID, jobs[3].ID}, ReorderUp, "")
		if err != nil {
			t.Fatal(err)
		}
		if moved {
			t.Fatalf("expected cross-pinned group split to be refused, got order: %+v", c.Snapshot().Jobs)
		}

		// Verify dragging 3-c before pinned 1-sent moves it ahead of 2-b
		// (movable order becomes [0-a, 3-c, 2-b] with pinned 1-sent fixed at index 1).
		jobs2, _ := fixtureJobs(t, []fixtureJob{
			{Name: "0-a.mp4", RandomID: 511},
			{Name: "1-sent.mp4", RandomID: 512, State: model.JobSent},
			{Name: "2-b.mp4", RandomID: 513},
			{Name: "3-c.mp4", RandomID: 514},
		})
		c2 := newLoadedAlbumController(t, &memoryQueueStore{jobs: jobs2, channel: testChannel()}, newFakeAlbumGateway())
		moved2, err := c2.ReorderJobs([]string{jobs2[3].ID}, ReorderBefore, jobs2[1].ID)
		if err != nil || !moved2 {
			t.Fatalf("ReorderBefore pinned = %v, %v", moved2, err)
		}
		if c2.Snapshot().Jobs[2].ID != jobs2[3].ID {
			t.Fatalf("expected job 3-c right after pinned 1-sent, got %+v", c2.Snapshot().Jobs)
		}
	})
}
