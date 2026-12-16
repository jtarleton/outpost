package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Getter streams one object.
type Getter interface {
	Open(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error)
}

// Progress reports transfer progress. Calls are serialized.
type Progress func(done, total int, bytes, totalBytes int64)

// ScanLocal walks dir and returns sizes and mtimes by slash-separated
// relative path. A missing dir is an empty map.
func ScanLocal(dir string) (map[string]Local, error) {
	out := map[string]Local{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == dir {
				return filepath.SkipDir
			}
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = Local{Size: info.Size(), ModTime: info.ModTime()}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	return out, err
}

// Execute downloads a plan's transfers into dir with `workers` in parallel.
// Each file is written to a temp name beside its destination and renamed,
// so a crash never leaves a truncated file that the next run would skip.
func Execute(ctx context.Context, g Getter, bucket, dir string, p SyncPlan, workers int, progress Progress) error {
	if workers <= 0 {
		workers = 8
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan Transfer)
	var done atomic.Int64
	var moved atomic.Int64
	var firstErr error
	var once sync.Once
	var progressMu sync.Mutex
	fail := func(err error) {
		once.Do(func() { firstErr = err; cancel() })
	}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				n, err := fetch(ctx, g, bucket, dir, t)
				if err != nil {
					fail(fmt.Errorf("%s: %w", t.Key, err))
					continue
				}
				if progress != nil {
					progressMu.Lock()
					progress(int(done.Add(1)), len(p.Transfers), moved.Add(n), p.Bytes)
					progressMu.Unlock()
				} else {
					done.Add(1)
					moved.Add(n)
				}
			}
		}()
	}
	for _, t := range p.Transfers {
		select {
		case jobs <- t:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func fetch(ctx context.Context, g Getter, bucket, dir string, t Transfer) (int64, error) {
	// SafeRel already ran in PlanSync; check containment again at the last
	// moment in case a plan was built elsewhere.
	rel, ok := SafeRel(t.Rel)
	if !ok {
		return 0, errors.New("unsafe path")
	}
	dest := filepath.Join(dir, filepath.FromSlash(rel))
	if r, err := filepath.Rel(dir, dest); err != nil || r == ".." || len(r) >= 3 && r[:3] == ".."+string(filepath.Separator) {
		return 0, errors.New("path escapes the files directory")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, err
	}

	rc, _, err := g.Open(ctx, bucket, t.Key)
	if err != nil {
		return 0, err
	}
	defer rc.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".outpost-*")
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(tmp, rc)
	cerr := tmp.Close()
	if err == nil && t.Size > 0 && n != t.Size {
		err = fmt.Errorf("short read: %d of %d bytes", n, t.Size)
	}
	if err = errors.Join(err, cerr); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	os.Chmod(tmp.Name(), 0o644)
	if !t.Mod.IsZero() {
		os.Chtimes(tmp.Name(), time.Now(), t.Mod)
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	return n, nil
}
