package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Jaaayden/telegram-uploader/internal/media"
	"github.com/Jaaayden/telegram-uploader/internal/model"
)

const (
	maxThumbnailCacheEntries = 400
	maxThumbnailBatch        = 24
	thumbnailWorkers         = 4
	thumbnailTimeout         = 10 * time.Second
)

type thumbnailTarget struct {
	key  string
	path string
	size int64
	mod  int64
}

type thumbFlight struct {
	done chan struct{}
	url  string
	err  error
}

// GetThumbnails returns small JPEG data URLs for the requested queued image
// job IDs and/or active scan candidate indexes. Paths are always resolved from
// server-side state so the WebView can never request arbitrary host files.
func (s *Service) GetThumbnails(jobIDs []string, scanToken string, scanIndexes []int) map[string]string {
	out := make(map[string]string)
	var targets []thumbnailTarget
	seenKeys := make(map[string]struct{})

	s.mu.Lock()
	if len(jobIDs) > 0 {
		wanted := make(map[string]struct{}, min(len(jobIDs), maxThumbnailBatch))
		for _, id := range jobIDs {
			if id == "" {
				continue
			}
			if _, dup := wanted[id]; dup {
				continue
			}
			wanted[id] = struct{}{}
			if len(wanted) >= maxThumbnailBatch {
				break
			}
		}
		found := 0
		for i := range s.snapshot.Jobs {
			job := s.snapshot.Jobs[i]
			if _, ok := wanted[job.ID]; !ok {
				continue
			}
			found++
			if job.EffectiveMediaKind() == model.MediaImage && !(job.ImageMetadata.ConvertUnsupported && job.ImageMetadata.Width == 0) {
				seenKeys[job.ID] = struct{}{}
				targets = append(targets, thumbnailTarget{
					key:  job.ID,
					path: job.Path,
					size: job.Size,
					mod:  job.ModTime.UnixNano(),
				})
			}
			if found >= len(wanted) {
				break
			}
		}
	}
	if scanToken != "" && len(scanIndexes) > 0 && s.scan != nil && s.scan.token == scanToken {
		for _, idx := range scanIndexes {
			if len(targets) >= maxThumbnailBatch {
				break
			}
			if idx < 0 || idx >= len(s.scan.candidates) {
				continue
			}
			key := fmt.Sprintf("%s:%d", scanToken, idx)
			if _, dup := seenKeys[key]; dup {
				continue
			}
			cand := s.scan.candidates[idx]
			if cand.EffectiveMediaKind() != model.MediaImage {
				continue
			}
			if cand.ImageMetadata.ConvertUnsupported && cand.ImageMetadata.Width == 0 {
				continue
			}
			seenKeys[key] = struct{}{}
			targets = append(targets, thumbnailTarget{
				key:  key,
				path: cand.Path,
				size: cand.Size,
				mod:  cand.ModTime.UnixNano(),
			})
		}
	}
	s.mu.Unlock()

	if len(targets) == 0 {
		return out
	}

	var uncached []thumbnailTarget
	s.mu.Lock()
	if s.thumbCache == nil {
		s.thumbCache = make(map[string]string)
	}
	for _, t := range targets {
		ck := thumbCacheKey(t)
		if val, ok := s.thumbCache[ck]; ok {
			if val != "" {
				out[t.key] = val
			}
		} else {
			uncached = append(uncached, t)
		}
	}
	s.mu.Unlock()

	if len(uncached) == 0 {
		return out
	}

	workers := min(thumbnailWorkers, len(uncached))
	workCh := make(chan thumbnailTarget, len(uncached))
	for _, t := range uncached {
		workCh <- t
	}
	close(workCh)

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range workCh {
				dataURL := s.loadThumbnailSingleFlight(t)
				if dataURL != "" {
					mu.Lock()
					out[t.key] = dataURL
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return out
}

func (s *Service) loadThumbnailSingleFlight(t thumbnailTarget) string {
	ck := thumbCacheKey(t)
	s.mu.Lock()
	if s.thumbCache == nil {
		s.thumbCache = make(map[string]string)
	}
	if val, ok := s.thumbCache[ck]; ok {
		s.mu.Unlock()
		return val
	}
	if s.thumbInFlight == nil {
		s.thumbInFlight = make(map[string]*thumbFlight)
	}
	if flight, ok := s.thumbInFlight[ck]; ok {
		s.mu.Unlock()
		select {
		case <-flight.done:
			return flight.url
		case <-s.rootCtx.Done():
			return ""
		}
	}
	flight := &thumbFlight{done: make(chan struct{})}
	s.thumbInFlight[ck] = flight
	sem := s.thumbSem
	s.mu.Unlock()

	var (
		dataURL string
		err     error
	)
	if sem != nil {
		select {
		case sem <- struct{}{}:
			ctx, cancel := context.WithTimeout(s.rootCtx, thumbnailTimeout)
			dataURL, err = media.GenerateThumbnailDataURL(ctx, t.path, media.DefaultThumbnailMaxDim)
			cancel()
			<-sem
		case <-s.rootCtx.Done():
			err = s.rootCtx.Err()
		}
	} else {
		ctx, cancel := context.WithTimeout(s.rootCtx, thumbnailTimeout)
		dataURL, err = media.GenerateThumbnailDataURL(ctx, t.path, media.DefaultThumbnailMaxDim)
		cancel()
	}

	if err != nil {
		dataURL = ""
	}
	flight.url = dataURL
	flight.err = err

	// Never negative-cache transient cancellations or timeouts.
	transient := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	s.mu.Lock()
	delete(s.thumbInFlight, ck)
	if !transient {
		if _, exists := s.thumbCache[ck]; !exists {
			for len(s.thumbCache) >= maxThumbnailCacheEntries && len(s.thumbOrder) > 0 {
				evict := s.thumbOrder[0]
				s.thumbOrder = s.thumbOrder[1:]
				delete(s.thumbCache, evict)
			}
			s.thumbOrder = append(s.thumbOrder, ck)
		}
		s.thumbCache[ck] = dataURL
	}
	s.mu.Unlock()
	close(flight.done)
	return dataURL
}

func thumbCacheKey(t thumbnailTarget) string {
	return fmt.Sprintf("%s|%d|%d", t.path, t.size, t.mod)
}
