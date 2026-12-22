package collector

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"go.uber.org/zap"

	"github.com/lsparey/simple-logging/internal/storage"
)

// tailBase is recent, so nothing depends on how old the lines are.
var tailBase = time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)

// criLine is line n of a container's log, stamped n seconds after tailBase.
func criLine(n int) string {
	return fmt.Sprintf("%s stdout F line-%04d\n", tailBase.Add(time.Duration(n)*time.Second).Format(time.RFC3339Nano), n)
}

func criLines(from, to int) string {
	var b strings.Builder
	for n := from; n < to; n++ {
		b.WriteString(criLine(n))
	}
	return b.String()
}

// tailFixture is one local pod's log directory on the node plus a store.
type tailFixture struct {
	t                  *testing.T
	pod                *corev1.Pod
	nodeLogs, logsRoot string
	dir                string // the container's log directory
}

func newTailFixture(t *testing.T) *tailFixture {
	t.Helper()
	pod := makePod("default", "local-pod")
	pod.Spec.NodeName = "node-a"
	f := &tailFixture{t: t, pod: pod, nodeLogs: t.TempDir(), logsRoot: t.TempDir()}
	f.dir = filepath.Join(f.nodeLogs, "default_local-pod_uid-1", "app")
	if err := os.MkdirAll(f.dir, 0755); err != nil {
		t.Fatal(err)
	}
	return f
}

// start runs a collector over the fixture until the returned func is called.
func (f *tailFixture) start() (stop func()) {
	coll := New(fake.NewSimpleClientset(f.pod), f.logsRoot, f.nodeLogs, zap.NewNop(), WithNodeName("node-a"))
	coll.recheckInterval, coll.rotationGrace = 300*time.Millisecond, 200*time.Millisecond
	coll.OnAdd(f.pod)
	return coll.Close
}

func (f *tailFixture) append(name, data string) {
	f.t.Helper()
	file, err := os.OpenFile(filepath.Join(f.dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(data); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tailFixture) rotate(suffix string) {
	f.t.Helper()
	path := filepath.Join(f.dir, "0.log")
	if err := os.Rename(path, path+"."+suffix); err != nil {
		f.t.Fatal(err)
	}
}

// stored returns the collected lines' content in file order, without
// restart separators.
func (f *tailFixture) stored() []string {
	f.t.Helper()
	segments, err := storage.ListSegments(f.logsRoot, "default", "local-pod", "app")
	if err != nil {
		f.t.Fatal(err)
	}
	var lines []string
	for _, s := range segments {
		data, err := os.ReadFile(filepath.Join(storage.ContainerDir(f.logsRoot, "default", "local-pod", "app"), s+".log"))
		if err != nil {
			f.t.Fatal(err)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if _, content, ok := strings.Cut(l, "] "); ok && !strings.HasPrefix(content, "--- ") {
				lines = append(lines, content)
			}
		}
	}
	return lines
}

// expect waits for exactly lines [0, n) to be stored, once each and in order.
func (f *tailFixture) expect(n int) {
	f.t.Helper()
	waitFor(f.t, 5*time.Second, func() bool { return len(f.stored()) >= n })
	f.expectNow(n)
}

func (f *tailFixture) expectNow(n int) {
	f.t.Helper()
	got := f.stored()
	for i := 0; i < max(n, len(got)); i++ {
		want, have := "(nothing)", "(nothing)"
		if i < n {
			want = fmt.Sprintf("line-%04d", i)
		}
		if i < len(got) {
			have = got[i]
		}
		if want != have {
			f.t.Fatalf("stored %d lines, want %d; first difference at %d: got %q, want %q", len(got), n, i, have, want)
		}
	}
}

func TestFileTail_FollowsRotation(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 5))
	defer f.start()()
	f.expect(5)

	for r := 1; r <= 3; r++ {
		suffix := fmt.Sprintf("rotated-%d", r)
		f.rotate(suffix)
		// The runtime writes to the renamed file until it opens the new one.
		f.append("0.log."+suffix, criLines(r*5, r*5+2))
		f.append("0.log", criLines(r*5+2, r*5+5))
		f.expect(r*5 + 5)
	}
}

func TestFileTail_ReadsTheLastLinesOfARotatedFile(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 5))
	defer f.start()()
	f.expect(5)

	// Written to the old file just after the new one appears, as happens
	// while the runtime is switching over.
	f.rotate("rotated")
	f.append("0.log", "")
	time.Sleep(50 * time.Millisecond)
	f.append("0.log.rotated", criLines(5, 8))
	f.append("0.log", criLines(8, 10))
	f.expect(10)
}

func TestFileTail_FollowsContainerRestartAfterRotation(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 3))
	defer f.start()()
	f.expect(3)
	f.rotate("rotated")
	f.append("0.log", criLines(3, 6))
	f.append("1.log", criLines(6, 9))
	f.expect(9)
}

func TestFileTail_JoinsAHalfWrittenLine(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 2))
	defer f.start()()
	f.expect(2)
	line := criLine(2)
	f.append("0.log", line[:len(line)-6])
	time.Sleep(100 * time.Millisecond)
	f.append("0.log", line[len(line)-6:]+criLine(3))
	f.expect(4)
}

// TestFileTail_FollowsRotationWithoutEvents covers inotify events that never
// arrive: the periodic check alone must be enough.
func TestFileTail_FollowsRotationWithoutEvents(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 5))
	defer f.start()()
	f.expect(5)

	// Replace the whole container directory, which leaves the watches behind.
	old := f.dir + "-old"
	if err := os.Rename(f.dir, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.dir, 0755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the events of the move itself pass
	f.append("0.log", criLines(5, 10))
	f.expect(10)
}

func TestNextTailFile(t *testing.T) {
	f := newTailFixture(t)
	path, nextPath := filepath.Join(f.dir, "0.log"), filepath.Join(f.dir, "1.log")
	f.append("0.log", "a")
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	check := func(when string, want tailStep) {
		t.Helper()
		if got := nextTailFile(file, path, nextPath); got != want {
			t.Errorf("%s: got %d, want %d", when, got, want)
		}
	}
	check("same file", tailSameFile)
	f.rotate("rotated")
	check("renamed, not replaced yet", tailSameFile)
	f.append("1.log", "c")
	check("restarted before a replacement appeared", tailRestarted)
	f.append("0.log", "b")
	check("rotated, then restarted", tailRotated)
}

func TestFileTail_JoinsAPartialLineSplitByRotation(t *testing.T) {
	f := newTailFixture(t)
	f.append("0.log", criLines(0, 2))
	defer f.start()()
	f.expect(2)
	ts := strings.Fields(criLine(2))[0]
	f.append("0.log", ts+" stdout P line-\n")
	f.rotate("rotated")
	f.append("0.log", ts+" stdout F 0002\n"+criLine(3))
	f.expect(4)
}
