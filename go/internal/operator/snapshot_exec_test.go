package operator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const fakeTenantPod = "tenant-pod"

// fakePods stands in for the tenant pod and the snapshot helper pod. Each field
// plays one command; every other helper command is recorded in helperCmds.
type fakePods struct {
	// tar plays `tar czf -` in the tenant pod.
	tar func(ctx context.Context, stdout io.Writer) error
	// receive plays the helper's `cat > <path>.tmp`.
	receive func(ctx context.Context, stdin io.Reader) error
	// verifyOut is what the helper's checksum check prints.
	verifyOut string
	// stored is what the helper's `cat <path>` serves.
	stored []byte

	mu         sync.Mutex
	unpacked   bytes.Buffer // what `tar xzf -` in the tenant pod read
	helperCmds []string
}

func (f *fakePods) exec(ctx context.Context, pod string, cmd []string, stdin io.Reader, stdout, _ io.Writer) error {
	joined := strings.Join(cmd, " ")
	switch {
	case pod == fakeTenantPod && strings.HasPrefix(joined, "tar czf"):
		return f.tar(ctx, stdout)
	case pod == fakeTenantPod && strings.HasPrefix(joined, "tar xzf"):
		f.mu.Lock()
		defer f.mu.Unlock()
		_, err := io.Copy(&f.unpacked, stdin)
		return err
	case pod == snapshotHelperPodName && strings.Contains(joined, "cat > "):
		return f.receive(ctx, stdin)
	case pod == snapshotHelperPodName && strings.Contains(joined, "sha256sum"):
		_, err := io.WriteString(stdout, f.verifyOut)
		return err
	case pod == snapshotHelperPodName && cmd[0] == "cat":
		_, err := stdout.Write(f.stored)
		return err
	case pod == snapshotHelperPodName:
		f.mu.Lock()
		defer f.mu.Unlock()
		f.helperCmds = append(f.helperCmds, joined)
		return nil
	}
	return errors.New("unexpected exec: " + pod + " " + joined)
}

func (f *fakePods) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.helperCmds...)
}

// newFakeSnapshotManager returns a SnapshotManager whose helper pod is already
// running and whose execs go to pods.
func newFakeSnapshotManager(t *testing.T, pods *fakePods) *SnapshotManager {
	t.Helper()
	helper := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: snapshotHelperPodName, Namespace: "boilerhouse"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	k8s := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(helper).Build()
	return &SnapshotManager{namespace: "boilerhouse", k8s: k8s, exec: pods.exec}
}

// writeInChunks writes b the way a stream arrives: several small writes.
func writeInChunks(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n := min(len(b), 4096)
		if _, err := w.Write(b[:n]); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// receiveAll stores everything the helper is sent.
func receiveAll(into *bytes.Buffer) func(context.Context, io.Reader) error {
	return func(_ context.Context, stdin io.Reader) error {
		_, err := io.Copy(into, stdin)
		return err
	}
}

// extractWithin runs ExtractAndStore and fails the test if it does not return
// in time, which is how a pipe left open would show.
func extractWithin(t *testing.T, sm *SnapshotManager, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- sm.ExtractAndStore(context.Background(), fakeTenantPod, "alice", "wl", []string{"/home/agent"})
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatal("ExtractAndStore did not return")
		return nil
	}
}

func TestExtractAndStore_StreamsTheArchiveAndCommitsItsChecksum(t *testing.T) {
	archive := bytes.Repeat([]byte("overlay bytes\n"), 50_000)
	var received bytes.Buffer
	pods := &fakePods{
		tar:     func(_ context.Context, out io.Writer) error { return writeInChunks(out, archive) },
		receive: receiveAll(&received),
	}
	sm := newFakeSnapshotManager(t, pods)

	require.NoError(t, extractWithin(t, sm, 10*time.Second))

	assert.Equal(t, archive, received.Bytes(), "the helper must receive the archive as tar wrote it")
	sum := sha256.Sum256(archive)
	cmds := pods.commands()
	require.Len(t, cmds, 1, "one commit after the stream")
	assert.Contains(t, cmds[0], hex.EncodeToString(sum[:]), "the sidecar records the streamed bytes' checksum")
	assert.Contains(t, cmds[0], "mv /snapshots/alice/wl.tar.gz.tmp /snapshots/alice/wl.tar.gz")
}

func TestExtractAndStore_OverTheCapIsErrSnapshotTooLarge(t *testing.T) {
	pods := &fakePods{
		tar: func(_ context.Context, out io.Writer) error {
			return writeInChunks(out, bytes.Repeat([]byte("x"), 64<<10))
		},
		receive: receiveAll(&bytes.Buffer{}),
	}
	sm := newFakeSnapshotManager(t, pods)
	sm.MaxArchiveBytes = 16 << 10

	err := extractWithin(t, sm, 10*time.Second)
	require.ErrorIs(t, err, ErrSnapshotTooLarge)
	for _, c := range pods.commands() {
		assert.NotContains(t, c, "mv ", "an archive over the cap is never committed")
	}
}

func TestExtractAndStore_TarFailureIsNotCommitted(t *testing.T) {
	pods := &fakePods{
		tar: func(_ context.Context, out io.Writer) error {
			_, _ = out.Write([]byte("partial"))
			return errors.New("tar: /home/agent: Cannot stat")
		},
		receive: receiveAll(&bytes.Buffer{}),
	}
	sm := newFakeSnapshotManager(t, pods)

	err := extractWithin(t, sm, 10*time.Second)
	require.ErrorContains(t, err, "Cannot stat")
	for _, c := range pods.commands() {
		assert.NotContains(t, c, "mv ", "a failed stream is never committed")
	}
}

// A failed stream removes its partial .tmp file, which can be gigabytes on the
// shared PVC.
func TestExtractAndStore_FailureRemovesThePartialArchive(t *testing.T) {
	for name, tar := range map[string]func(context.Context, io.Writer) error{
		"over the cap": func(_ context.Context, out io.Writer) error {
			return writeInChunks(out, bytes.Repeat([]byte("x"), 64<<10))
		},
		"tar fails": func(_ context.Context, out io.Writer) error {
			_, _ = out.Write([]byte("partial"))
			return errors.New("tar failed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			pods := &fakePods{tar: tar, receive: receiveAll(&bytes.Buffer{})}
			sm := newFakeSnapshotManager(t, pods)
			sm.MaxArchiveBytes = 16 << 10

			require.Error(t, extractWithin(t, sm, 10*time.Second))
			assert.Contains(t, pods.commands(), "rm -f /snapshots/alice/wl.tar.gz.tmp")
		})
	}
}

// A helper that stops reading must end the tar side too, or its goroutine
// blocks on the pipe for ever.
func TestExtractAndStore_HelperFailureEndsTheStream(t *testing.T) {
	pods := &fakePods{
		tar: func(_ context.Context, out io.Writer) error {
			return writeInChunks(out, bytes.Repeat([]byte("x"), 8<<20))
		},
		receive: func(_ context.Context, in io.Reader) error {
			_, _ = io.ReadFull(in, make([]byte, 1024))
			return errors.New("cat: write error: No space left on device")
		},
	}
	sm := newFakeSnapshotManager(t, pods)

	err := extractWithin(t, sm, 10*time.Second)
	require.ErrorContains(t, err, "No space left")
}

// An exec into a hung pod ends at ExecTimeout.
func TestExtractAndStore_HungPodEndsAtTheExecTimeout(t *testing.T) {
	pods := &fakePods{
		tar: func(ctx context.Context, _ io.Writer) error {
			<-ctx.Done()
			return ctx.Err()
		},
		receive: receiveAll(&bytes.Buffer{}),
	}
	sm := newFakeSnapshotManager(t, pods)
	sm.ExecTimeout = 200 * time.Millisecond

	err := extractWithin(t, sm, 10*time.Second)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestInjectSnapshot_StreamsAVerifiedArchiveIntoThePod(t *testing.T) {
	archive := bytes.Repeat([]byte("saved workspace\n"), 50_000)
	pods := &fakePods{verifyOut: "ok\n", stored: archive}
	sm := newFakeSnapshotManager(t, pods)

	require.NoError(t, sm.InjectSnapshot(context.Background(), fakeTenantPod, "alice", "wl"))
	assert.Equal(t, archive, pods.unpacked.Bytes())
}

func TestInjectSnapshot_MissingArchiveRestoresNothing(t *testing.T) {
	pods := &fakePods{verifyOut: "empty\n", stored: []byte("must not be read")}
	sm := newFakeSnapshotManager(t, pods)

	require.NoError(t, sm.InjectSnapshot(context.Background(), fakeTenantPod, "alice", "wl"))
	assert.Zero(t, pods.unpacked.Len(), "nothing reaches the tenant pod")
}
