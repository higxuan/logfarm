package logfarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func batchOptions(t *testing.T) Option {
	return Option{FileName: filepath.Join(t.TempDir(), "requests"), FileSuffix: "log", ChanBuffer: 4, MoveFileType: 2}
}
func stopBatch(t *testing.T, l *HourlyBatch) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
func TestHourlyBatchMatchesLegacyAndDrains(t *testing.T) {
	o := batchOptions(t)
	l, err := NewHourlyBatch(o, nil)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for i := 0; i < 800; i++ {
		v := []string{fmt.Sprint(i), strings.Repeat("值", 90), "tail"}
		want.WriteString(strings.Join(v, "|") + "\n")
		if !l.WriteLog(v) {
			t.Fatal("enqueue rejected")
		}
	}
	stopBatch(t, l)
	stopBatch(t, l)
	got, err := os.ReadFile(o.FileName + ".log")
	if err != nil || string(got) != want.String() {
		t.Fatalf("file mismatch, len=%d err=%v", len(got), err)
	}
	if l.WriteLog([]string{"after stop"}) {
		t.Fatal("accepted after shutdown")
	}
}
func TestHourlyBatchFlushesWithoutShutdown(t *testing.T) {
	o := batchOptions(t)
	l, err := NewHourlyBatch(o, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stopBatch(t, l)
	l.WriteLog([]string{"payload"})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(o.FileName + ".log"); string(b) == "payload\n" {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("idle flush did not write")
}
func TestHourlyBatchStartupRotationAndNoClobber(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(fmt.Sprint(exists), func(t *testing.T) {
			o := batchOptions(t)
			old := time.Now().Add(-2 * time.Hour)
			active := o.FileName + ".log"
			archive := o.FileName + "_" + old.Format("2006010215") + ".log"
			if err := os.WriteFile(active, []byte("old\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(active, old, old); err != nil {
				t.Fatal(err)
			}
			if exists {
				if err := os.WriteFile(archive, []byte("archive\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			l, err := NewHourlyBatch(o, nil)
			if exists {
				if err == nil {
					stopBatch(t, l)
					t.Fatal("archive collision succeeded")
				}
				a, _ := os.ReadFile(archive)
				b, _ := os.ReadFile(active)
				if string(a) != "archive\n" || string(b) != "old\n" {
					t.Fatalf("clobbered: %q %q", a, b)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			l.WriteLog([]string{"new"})
			stopBatch(t, l)
			a, _ := os.ReadFile(archive)
			b, _ := os.ReadFile(active)
			if string(a) != "old\n" || string(b) != "new\n" {
				t.Fatalf("rotation: %q %q", a, b)
			}
		})
	}
}
func TestHourlyBatchRetriesPartialWithoutDuplicates(t *testing.T) {
	o := batchOptions(t)
	injected := errors.New("simulated disk full")
	seen := make(chan struct{}, 1)
	calls := 0
	l, err := newHourlyBatch(o, func(e BatchEvent) {
		if e.Err != nil {
			select {
			case seen <- struct{}{}:
			default:
			}
		}
	},
		func(f *os.File, p []byte) (int, error) {
			calls++
			if calls == 1 {
				n, e := f.Write(p[:4])
				if e != nil {
					return n, e
				}
				return n, injected
			}
			return f.Write(p)
		})
	if err != nil {
		t.Fatal(err)
	}
	l.WriteLog([]string{"first"})
	l.WriteLog([]string{"second"})
	stopBatch(t, l)
	b, _ := os.ReadFile(o.FileName + ".log")
	if string(b) != "first\nsecond\n" {
		t.Fatalf("got %q", b)
	}
	select {
	case <-seen:
	default:
		t.Fatal("write error not surfaced")
	}
}
func TestHourlyBatchBlockedProducerAndShutdownTimeout(t *testing.T) {
	o := batchOptions(t)
	o.ChanBuffer = 1
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	l, err := newHourlyBatch(o, nil, func(f *os.File, p []byte) (int, error) {
		once.Do(func() { close(entered); <-release })
		return f.Write(p)
	})
	if err != nil {
		t.Fatal(err)
	}
	l.WriteLog([]string{"one"})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("write not entered")
	}
	l.WriteLog([]string{"two"})
	blocked := make(chan bool, 1)
	go func() { blocked <- l.WriteLog([]string{"three"}) }()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	err = l.Shutdown(ctx)
	var pending *BatchShutdownError
	if !errors.As(err, &pending) || pending.Pending != 2 {
		t.Fatalf("expected 2 pending, got %v", err)
	}
	if <-blocked {
		t.Fatal("blocked admission was not cancelled")
	}
	close(release)
	stopBatch(t, l)
	b, _ := os.ReadFile(o.FileName + ".log")
	if string(b) != "one\ntwo\n" {
		t.Fatalf("got %q", b)
	}
}

func TestHourlySinkCrossHourAppendAndStrictRetention(t *testing.T) {
	o := batchOptions(t)
	old := time.Date(2026, 12, 2, 15, 59, 0, 0, time.FixedZone("CST", 8*3600))
	s := hourlySink{base: o.FileName, ext: ".log", hour: hourStart(old), keep: 1}
	emit := func(e BatchEvent) { t.Fatalf("unexpected event: %+v", e) }
	if err := s.advance(old, emit); err != nil {
		t.Fatal(err)
	}
	if _, err := s.file.WriteString("old\n"); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{"2026120213", "2026120214", "keep_me", "2026120213.extra"} {
		if err := os.WriteFile(o.FileName+"_"+tail+".log", []byte("existing"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.advance(old.Add(time.Minute), emit); err != nil {
		t.Fatal(err)
	}
	if _, err := s.file.WriteString("new\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	for tail, want := range map[string]string{".log": "new\n", "_2026120215.log": "old\n", "_2026120214.log": "existing", "_keep_me.log": "existing", "_2026120213.extra.log": "existing"} {
		b, err := os.ReadFile(o.FileName + tail)
		if err != nil || string(b) != want {
			t.Fatalf("%s: got %q, %v", tail, b, err)
		}
	}
	if _, err := os.Stat(o.FileName + "_2026120213.log"); !os.IsNotExist(err) {
		t.Fatalf("old archive not pruned: %v", err)
	}
}

func TestHourlyBatchSustainedWritesCoalesce(t *testing.T) {
	o := batchOptions(t)
	o.ChanBuffer = 2000
	writes := 0
	l, err := newHourlyBatch(o, nil, func(f *os.File, p []byte) (int, error) { writes++; return f.Write(p) })
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 1023)
	for i := 0; i < 10000; i++ {
		if !l.WriteLog([]string{line}) {
			t.Fatal("enqueue rejected")
		}
	}
	stopBatch(t, l)
	info, err := os.Stat(o.FileName + ".log")
	if err != nil || info.Size() != 10000*1024 {
		t.Fatalf("output size mismatch: %v %v", info, err)
	}
	t.Logf("%d file Write calls for 10000 records", writes)
	if writes > 5000 {
		t.Fatalf("write calls not reduced by 50%%: %d", writes)
	}
}

func TestHourlyBatchPacedWritesCoalesce(t *testing.T) {
	o := batchOptions(t)
	o.ChanBuffer = 2000
	calls := 0
	l, err := newHourlyBatch(o, nil, func(f *os.File, p []byte) (int, error) { calls++; return f.Write(p) })
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 1399)
	const records = 10000
	start := time.Now()
	for i := 0; i < records; i++ {
		if i%15 == 0 {
			if left := time.Until(start.Add(time.Duration(i/15) * 5 * time.Millisecond)); left > 0 {
				time.Sleep(left)
			}
		}
		if !l.WriteLog([]string{line}) {
			t.Fatal("enqueue rejected")
		}
	}
	stopBatch(t, l)
	info, err := os.Stat(o.FileName + ".log")
	if err != nil || info.Size() != records*1400 {
		t.Fatalf("output size mismatch: %v %v", info, err)
	}
	t.Logf("%d file Write calls over %s for %d records", calls, time.Since(start).Round(time.Millisecond), records)
	if calls > records/2 {
		t.Fatalf("write calls not reduced by 50%%: %d", calls)
	}
}
