package api

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	pb "github.com/lsparey/simple-logging/gen/simplelog/v1"
)

// switchChecker is an ActiveChecker whose pods can be started and stopped
// while a tail is reading it.
type switchChecker struct {
	fakeChecker
	mu sync.Mutex
	on map[string]bool
}

func (c *switchChecker) set(pod string, active bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.on == nil {
		c.on = map[string]bool{}
	}
	c.on["default/"+pod] = active
}

func (c *switchChecker) IsActive(namespace, pod string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.on[namespace+"/"+pod]
}

func tailLine(pod, second, message string) string {
	return "2026-05-20T10:00:" + second + "Z [default/" + pod + "/app] " + message
}

func tailSegment(dir, pod string) string {
	return filepath.Join(dir, "default", pod, "app", "2026-05-20.log")
}

// startWorkloadTail starts a tail and waits until the server
// reports that the tail is running.
var testTailTiming = tailTiming{poll: 20 * time.Millisecond, discovery: 100 * time.Millisecond, idle: 200 * time.Millisecond}

func startWorkloadTail(t *testing.T, dir string, checker *switchChecker, req *pb.StreamWorkloadLogsRequest) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	lines := make(chan string, 64)
	done := make(chan struct{})
	svc := NewLogService(dir, checker, checker)
	svc.tailTiming = testTailTiming
	client := newTestClient(t, svc)
	go func() {
		defer close(done)
		// This returns once the headers arrive, before any line is written.
		stream, err := client.StreamWorkloadLogs(ctx, connect.NewRequest(req))
		started <- err
		if err != nil {
			return
		}
		defer stream.Close()
		for stream.Receive() {
			lines <- stream.Msg().Line
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no headers: the client can't tell that a quiet tail is running")
	}
	return lines
}

// expectLines waits for want, by message and in any order, then checks that
// nothing else arrives while several more discovery passes run.
func expectLines(t *testing.T, lines <-chan string, want ...string) {
	t.Helper()
	var got []string
	deadline := time.After(10 * time.Second)
	for len(got) < len(want) {
		select {
		case line := <-lines:
			_, message, _ := strings.Cut(line, "] ")
			got = append(got, message)
		case <-deadline:
			t.Fatalf("timed out: got %q, want %q", got, want)
		}
	}
	settle := time.After(10 * testTailTiming.discovery)
	for {
		select {
		case line := <-lines:
			_, message, _ := strings.Cut(line, "] ")
			got = append(got, message)
			continue
		case <-settle:
		}
		break
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestStreamWorkloadLogs_FollowsARollout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checker := &switchChecker{}
	writeLogFile(t, dir, "default", "web-old", []string{tailLine("web-old", "00", "old history")})
	recordOwner(t, dir, "default", "web-old", "Deployment", "web", "")
	checker.set("web-old", true)

	lines := startWorkloadTail(t, dir, checker, &pb.StreamWorkloadLogsRequest{Namespace: "default", Kind: "Deployment", Name: "web"})
	appendLine(t, tailSegment(dir, "web-old"), tailLine("web-old", "01", "old live"))

	// The collector records the owner and marks the pod active, then its first lines arrive.
	recordOwner(t, dir, "default", "web-new", "Deployment", "web", "")
	recordOwner(t, dir, "default", "api-new", "Deployment", "api", "")
	checker.set("web-new", true)
	checker.set("api-new", true)
	appendLine(t, tailSegment(dir, "web-new"), tailLine("web-new", "02", "new first line"))
	appendLine(t, tailSegment(dir, "web-new"), tailLine("web-new", "03", "new second line"))
	appendLine(t, tailSegment(dir, "api-new"), tailLine("api-new", "03", "another workload"))
	checker.set("web-old", false)
	appendLine(t, tailSegment(dir, "web-old"), tailLine("web-old", "04", "old last words"))

	expectLines(t, lines, "old live", "new first line", "new second line", "old last words")
}

func TestStreamWorkloadLogs_NamespaceWideFollowsNewPods(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checker := &switchChecker{}
	writeLogFile(t, dir, "default", "web", []string{tailLine("web", "00", "history")})
	checker.set("web", true)

	lines := startWorkloadTail(t, dir, checker, &pb.StreamWorkloadLogsRequest{Namespace: "default"})
	checker.set("job", true)
	appendLine(t, tailSegment(dir, "job"), tailLine("job", "01", "job line"))
	expectLines(t, lines, "job line")
}

// A StatefulSet's pod comes back under the same name, so its history must not
// be replayed, nor anything it wrote before the tail noticed it be missed.
func TestStreamWorkloadLogs_PicksUpAPodThatReturns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checker := &switchChecker{}
	writeLogFile(t, dir, "default", "cache-0", []string{tailLine("cache-0", "00", "history")})
	recordOwner(t, dir, "default", "cache-0", "StatefulSet", "cache", "")

	lines := startWorkloadTail(t, dir, checker, &pb.StreamWorkloadLogsRequest{Namespace: "default", Kind: "StatefulSet", Name: "cache"})
	appendLine(t, tailSegment(dir, "cache-0"), tailLine("cache-0", "01", "back again"))
	checker.set("cache-0", true)
	expectLines(t, lines, "back again")
}

// A stopped pod isn't polled for ever, but its place is kept.
func TestPodTail_StopsWhenIdleAndCarriesOn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLogFile(t, dir, "default", "web", []string{tailLine("web", "00", "history")})
	tail := newPodTail(dir, "default", "web")
	if err := tail.skipHistory(); err != nil {
		t.Fatal(err)
	}
	var got []string
	run := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := tail.run(ctx, testTailTiming, func() bool { return true }, func(line string) error {
			_, message, _ := strings.Cut(line, "] ")
			got = append(got, message)
			return nil
		})
		if err != nil || ctx.Err() != nil {
			t.Fatalf("run didn't stop by itself: %v, %v", err, ctx.Err())
		}
		if tail.containers["app"].f != nil {
			t.Error("a stopped tail left its file open")
		}
	}

	appendLine(t, tailSegment(dir, "web"), tailLine("web", "01", "last words"))
	run()
	appendLine(t, tailSegment(dir, "web"), tailLine("web", "02", "while not polled"))
	run()
	if want := []string{"last words", "while not polled"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Pods stored by versions that didn't record owners get one when the
// collector next sees them. That must not replay their history.
func TestStreamWorkloadLogs_OwnerRecordedLate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	checker := &switchChecker{}
	for _, pod := range []string{"web-1", "web-2"} {
		writeLogFile(t, dir, "default", pod, []string{tailLine(pod, "00", "history")})
		checker.set(pod, true)
	}
	recordOwner(t, dir, "default", "web-1", "Deployment", "web", "")

	lines := startWorkloadTail(t, dir, checker, &pb.StreamWorkloadLogsRequest{Namespace: "default", Kind: "Deployment", Name: "web"})
	// web-3 is new, but its owner isn't known when it is first seen.
	checker.set("web-3", true)
	appendLine(t, tailSegment(dir, "web-3"), tailLine("web-3", "01", "web-3 first line"))
	time.Sleep(10 * testTailTiming.discovery)
	recordOwner(t, dir, "default", "web-2", "Deployment", "web", "")
	recordOwner(t, dir, "default", "web-3", "Deployment", "web", "")
	time.Sleep(10 * testTailTiming.discovery)
	appendLine(t, tailSegment(dir, "web-2"), tailLine("web-2", "02", "web-2 live"))
	expectLines(t, lines, "web-2 live", "web-3 first line")
}

func TestPodTail_FinishesASegmentBeforeTheNext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLogFile(t, dir, "default", "web", []string{tailLine("web", "00", "history")})
	tail := newPodTail(dir, "default", "web")
	defer tail.close()
	if err := tail.skipHistory(); err != nil {
		t.Fatal(err)
	}
	var got []string
	collect := func(line string) error {
		_, message, _ := strings.Cut(line, "] ")
		got = append(got, message)
		return nil
	}
	drain := func() {
		t.Helper()
		if _, err := tail.drain(collect); err != nil {
			t.Fatal(err)
		}
	}

	drain()
	// The day's last lines and the next day's first arrive between two polls.
	appendLine(t, tailSegment(dir, "web"), tailLine("web", "59", "last of the day"))
	appendLine(t, filepath.Join(dir, "default", "web", "app", "2026-05-21.log"), "2026-05-21T00:00:00Z [default/web/app] first of the next")
	drain()

	// A tail closed halfway through a line carries on from the same place.
	path := filepath.Join(dir, "default", "web", "app", "2026-05-21.log")
	write := func(s string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write("2026-05-21T00:00:01Z [default/web/app] written in")
	drain()
	tail.close()
	write(" two parts\n")
	drain()

	want := []string{"last of the day", "first of the next", "written in two parts"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
