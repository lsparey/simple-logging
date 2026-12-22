package collector

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"go.uber.org/zap"

	"github.com/lsparey/simple-logging/internal/storage"
)

func TestFileTail_ResumesWhereItStoppedAfterARestart(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 4000)) // long enough to need the seek
	stop := f.start()
	f.expect(4000)
	stop()

	f.append("0.log", criLines(4000, 4010))
	stop = f.start()
	f.expect(4010)
	stop()

	// Nothing new was written this time, so nothing is stored again.
	stop = f.start()
	time.Sleep(300 * time.Millisecond)
	f.expectNow(4010)
	f.append("0.log", criLine(4010))
	f.expect(4011)
	stop()
}

func TestFileTail_ResumesIntoAFileRotatedWhileStopped(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 5))
	stop := f.start()
	f.expect(5)
	stop()
	f.rotate("rotated")
	f.append("0.log", criLines(5, 9))
	defer f.start()()
	f.expect(9)
}

// podLogServer serves the pod log API the way the kubelet does: whole lines
// from SinceTime, to the second. lines is called for each log request and
// returns how many lines the pod has logged, at two a second.
func podLogServer(t *testing.T, phase corev1.PodPhase, lines func() int) kubernetes.Interface {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/log") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"kind":"Pod","apiVersion":"v1","metadata":{"name":"local-pod","namespace":"default","uid":"uid-1"},"status":{"phase":%q}}`, phase)
			return
		}
		var since time.Time
		if s := r.URL.Query().Get("sinceTime"); s != "" {
			since, _ = time.Parse(time.RFC3339, s)
		}
		for n := range lines() {
			ts := tailBase.Add(time.Duration(n) * 500 * time.Millisecond)
			if !ts.Before(since) {
				fmt.Fprintf(w, "%s line-%04d\n", ts.Format(time.RFC3339Nano), n)
			}
		}
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestAPIStream_ResumesWhereItStoppedAfterARestart(t *testing.T) {
	f := newTailFixture(t)
	f.pod.Spec.NodeName = "node-b"
	var logged atomic.Int64
	cs := podLogServer(t, corev1.PodSucceeded, func() int { return int(logged.Load()) })
	for _, n := range []int{5, 9, 9} {
		logged.Store(int64(n))
		coll := New(cs, f.logsRoot, f.nodeLogs, zap.NewNop(), WithNodeName("node-a"))
		coll.OnAdd(f.pod)
		f.expect(n)
		time.Sleep(100 * time.Millisecond)
		f.expectNow(n)
		coll.Close()
	}
}

// TestAPIStream_ReconnectingRepeatsNothing covers a quiet pod whose stream
// keeps being dropped: SinceTime is a whole second, so each new stream begins
// with lines the last one already delivered.
func TestAPIStream_ReconnectingRepeatsNothing(t *testing.T) {
	f := newTailFixture(t)
	f.pod.Spec.NodeName = "node-b"
	var requests atomic.Int64
	// A new line every third stream, up to 8.
	cs := podLogServer(t, corev1.PodRunning, func() int { return min(2+int(requests.Add(1))/3, 8) })
	coll := New(cs, f.logsRoot, f.nodeLogs, zap.NewNop(), WithNodeName("node-a"))
	coll.apiMinBackoff, coll.apiMaxBackoff = time.Millisecond, time.Millisecond
	defer coll.Close()
	coll.OnAdd(f.pod)
	if !waitFor(t, 10*time.Second, func() bool { return requests.Load() > 30 }) {
		t.Fatal("stream was not reopened")
	}
	f.expectNow(8)
}

// TestReceivedLines_KeepsWhatACutShortStreamDidNotRepeat: a stream that drops
// while still repeating stored lines must not make the rest look new.
func TestReceivedLines_KeepsWhatACutShortStreamDidNotRepeat(t *testing.T) {
	line := func(ts time.Time, s string) string { return storedLine(ts, "ns", "p", "c", s) }
	late := tailBase.Add(700 * time.Millisecond)
	stored := &resumePoint{from: tailBase.Add(-time.Second), stored: map[string]int{
		line(tailBase.Add(-time.Second), "old"): 1, line(tailBase, "a"): 1, line(late, "b"): 1, line(late, "c"): 2,
	}}
	var got receivedLines
	if got.resumeAfter(stored) != stored {
		t.Error("a stream that delivered nothing should leave the resume point alone")
	}
	got.add(tailBase, line(tailBase, "a"))
	r := got.resumeAfter(stored)
	if !r.from.Equal(tailBase) || len(r.stored) != 3 {
		t.Errorf("from %s, stored %v", r.from, r.stored)
	}
	// Each stream works on its own copy, so skipping there leaves r complete.
	if c := r.clone(); !c.skip(tailBase, line(tailBase, "a")) || c.skip(tailBase, line(tailBase, "a")) {
		t.Error("the copy should skip the line once")
	}
	for _, s := range []string{"a", "b", "c", "c"} {
		ts := late
		if s == "a" {
			ts = tailBase
		}
		if !r.skip(ts, line(ts, s)) {
			t.Errorf("%q would be stored again", s)
		}
	}
	if r.skip(late, line(late, "d")) {
		t.Error("a new line would be skipped")
	}
}

// TestFileTail_ResumesBetweenLinesWithTheSameTimestamp: the last stored
// timestamp alone doesn't say which of these lines are stored.
func TestFileTail_ResumesBetweenLinesWithTheSameTimestamp(t *testing.T) {
	f := newTailFixture(t)
	ts := strings.Fields(criLine(0))[0]
	line := func(n int) string { return fmt.Sprintf("%s stdout F line-%04d\n", ts, n) }
	f.append("0.log", line(0)+line(1))
	stop := f.start()
	f.expect(2)
	stop()
	f.append("0.log", line(2)+line(3))
	defer f.start()()
	f.expect(4)
}

func TestFileTail_ResumesAfterAContainerRestartWhileStopped(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 5))
	stop := f.start()
	f.expect(5)
	stop()
	f.append("0.log", criLines(5, 7))
	f.rotate("20260101-000000")
	f.append("0.log", criLines(7, 9))
	f.append("1.log", criLines(9, 12))
	f.append("0.log.20250101-000000.gz", "compressed\n")
	f.append("0.log.20250102-000000.tmp", "being compressed\n")
	f.pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", RestartCount: 1}}
	defer f.start()()
	f.expect(12)
}

// TestFileTail_KeepsLinesAfterTheClockGoesBack: only lines that were there at
// startup can already be stored, whatever later ones are stamped.
func TestFileTail_KeepsLinesAfterTheClockGoesBack(t *testing.T) {
	f := newTailFixture(t)
	line := func(at, n int) string {
		return strings.Replace(criLine(at), fmt.Sprintf("line-%04d", at), fmt.Sprintf("line-%04d", n), 1)
	}
	f.append("0.log", line(100, 0))
	stop := f.start()
	f.expect(1)
	stop()
	defer f.start()()
	time.Sleep(200 * time.Millisecond)
	f.append("0.log", line(10, 1))
	f.expect(2)
}

func TestSeekToTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.log")
	const n = 10000
	if err := os.WriteFile(path, []byte(criLines(0, n)), 0644); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	size, _ := file.Seek(0, io.SeekEnd)
	for _, target := range []int{0, 1, 777, n / 2, n - 2, n - 1, n + 5} {
		if err := seekToTime(file, tailBase.Add(time.Duration(target)*time.Second)); err != nil {
			t.Fatal(err)
		}
		at, _ := file.Seek(0, io.SeekCurrent)
		want := size * int64(min(target, n)) / n
		if at > want || want-at > 2*resumeWindow {
			t.Errorf("line %d is at %d, seeked to %d", target, want, at)
		}
		if at%int64(len(criLine(0))) != 0 {
			t.Errorf("line %d: %d is not the start of a line", target, at)
		}
	}
}

func TestLoadResumePoint(t *testing.T) {
	dir := t.TempDir()
	at := func(s string) time.Time {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	w, err := storage.NewSegmentWriter(dir, "ns", "p", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line := func(ts, content string) string { return storedLine(at(ts), "ns", "p", "c", content) }
	write := func(ts, content string) {
		t.Helper()
		if !w.Write(at(ts), line(ts, content)) {
			t.Fatal("write failed")
		}
	}
	load := func(wantFrom string) *resumePoint {
		t.Helper()
		r, err := loadResumePoint(dir, "ns", "p", "c")
		if err != nil || r == nil {
			t.Fatalf("loadResumePoint = %v, %v", r, err)
		}
		if !r.from.Equal(at(wantFrom)) {
			t.Errorf("from = %s, want %s", r.from, wantFrom)
		}
		return r
	}

	if r, err := loadResumePoint(dir, "ns", "p", "c"); r != nil || err != nil {
		t.Errorf("empty store: %v, %v", r, err)
	}
	// With nothing else stored, a separator still says how far we got.
	write("2026-05-19T09:00:00Z", podRestartedPrefix+"2026-05-19T09:00:00Z ---")
	load("2026-05-19T09:00:00Z")

	// Lines longer than the first window, and an overlap into yesterday.
	long := strings.Repeat("x", storage.MaxLineBytes+10)
	write("2026-05-20T10:00:00Z", "early")
	write("2026-05-20T23:59:59.5Z", long)
	write("2026-05-20T23:59:59.5Z", long)
	write("2026-05-21T00:00:00.2Z", "a")
	// Separators carry the collector's clock, not a source timestamp.
	write("2026-05-21T11:00:00Z", podRestartedPrefix+"2026-05-21T11:00:00Z ---")
	write("2026-05-22T11:00:00Z", containerRestartedPrefix+"2026-05-22T11:00:00Z ---")
	// Older segments are not read: this one can't be, as it links to itself.
	unreadable := storage.SegmentPath(dir, "ns", "p", "c", at("2026-05-01T00:00:00Z"))
	if err := os.Symlink(unreadable, unreadable); err != nil {
		t.Fatal(err)
	}
	r := load("2026-05-20T23:59:59Z")
	for _, c := range []struct {
		ts, content string
		want        bool
	}{
		{"2026-05-20T10:00:00Z", "anything earlier", true},
		{"2026-05-20T23:59:59.5Z", long, true},
		{"2026-05-20T23:59:59.5Z", long, true},
		{"2026-05-20T23:59:59.5Z", long, false}, // stored twice, not three times
		{"2026-05-21T00:00:00.2Z", "a", true},
		{"2026-05-21T00:00:00.2Z", "b", false},
		{"2026-05-21T00:00:01Z", "a", false},
	} {
		if got := r.skip(at(c.ts), line(c.ts, c.content)); got != c.want {
			t.Errorf("skip(%s %.20s) = %v, want %v", c.ts, c.content, got, c.want)
		}
	}
}
