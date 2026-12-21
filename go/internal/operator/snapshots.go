package operator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	snapshotsPVCName      = "boilerhouse-snapshots"
	snapshotHelperPodName = "boilerhouse-snapshot-helper"
	snapshotHelperImage   = "busybox:1.36"
	snapshotsPVCSize      = "50Gi"
	snapshotsMountPath    = "/snapshots"
	snapshotHelperUID     = int64(65534) // nobody

	// defaultMaxSnapshotBytes caps one snapshot archive, so one large workspace
	// cannot fill the shared snapshots PVC or hold a claim's finalizer for long.
	defaultMaxSnapshotBytes = int64(8) << 30 // 8 GiB
)

// ErrSnapshotTooLarge reports an archive over the configured cap. Retrying
// cannot make a workspace smaller, so the claim reconciler releases or deletes
// the claim without a snapshot instead of retrying.
var ErrSnapshotTooLarge = errors.New("snapshot archive exceeds the configured limit")

// cappedWriter counts the bytes written through it and fails any write that
// would take the total past max (0 means no cap). exceeded records the breach,
// because the write error comes back wrapped by the exec stream.
type cappedWriter struct {
	w        io.Writer
	max      int64
	n        int64
	exceeded bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.max > 0 && c.n+int64(len(p)) > c.max {
		c.exceeded = true
		return 0, fmt.Errorf("%w (%d bytes)", ErrSnapshotTooLarge, c.max)
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Snapshotter abstracts overlay snapshot storage so the claim reconciler can
// be unit-tested without a real kubectl-backed SnapshotManager.
type Snapshotter interface {
	HasSnapshot(ctx context.Context, tenantId, workloadName string) (bool, error)
	InjectSnapshot(ctx context.Context, podName, tenantId, workloadName string) error
	ExtractAndStore(ctx context.Context, podName, tenantId, workloadName string, overlayDirs []string) error
	DeleteSnapshot(ctx context.Context, tenantId, workloadName string) error
}

// SnapshotManager handles storing and retrieving tenant overlay snapshots.
// It uses kubectl exec to interact with Pods and a long-running helper Pod
// that mounts the shared snapshots PVC for file I/O.
type SnapshotManager struct {
	namespace  string
	k8s        client.Client
	restConfig *rest.Config
	clientset  *kubernetes.Clientset

	// MaxArchiveBytes caps one snapshot archive; 0 means the default. Exported so
	// the operator can size it per deployment and tests can set it small.
	MaxArchiveBytes int64

	// ExecTimeout bounds one exec into a pod; 0 means defaultSnapshotExecTimeout.
	ExecTimeout time.Duration

	// exec runs a command in a pod. nil means an exec through the API server;
	// tests set it to stand in for the pods.
	exec func(ctx context.Context, podName string, command []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// execTimeout is the effective per-exec bound.
func (s *SnapshotManager) execTimeout() time.Duration {
	if s.ExecTimeout > 0 {
		return s.ExecTimeout
	}
	return defaultSnapshotExecTimeout
}

// maxArchiveBytes is the effective cap.
func (s *SnapshotManager) maxArchiveBytes() int64 {
	if s.MaxArchiveBytes > 0 {
		return s.MaxArchiveBytes
	}
	return defaultMaxSnapshotBytes
}

// ParseMaxSnapshotBytes reads MAX_SNAPSHOT_BYTES. A missing, malformed or
// non-positive value means the default, never "no cap".
func ParseMaxSnapshotBytes(v string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n <= 0 {
		return defaultMaxSnapshotBytes
	}
	return n
}

// NewSnapshotManager creates a new SnapshotManager for the given namespace.
// restConfig is the in-cluster config used to exec into pods via client-go
// remotecommand — the operator image ships no kubectl binary.
func NewSnapshotManager(namespace string, k8s client.Client, restConfig *rest.Config) *SnapshotManager {
	s := &SnapshotManager{
		namespace:  namespace,
		k8s:        k8s,
		restConfig: restConfig,
	}
	if restConfig != nil {
		// Built once here rather than per exec; podExec reports the error if
		// this failed (or restConfig was nil).
		s.clientset, _ = kubernetes.NewForConfig(restConfig)
	}
	return s
}

// podExec runs a command inside a pod over the in-cluster API using client-go's
// SPDY remotecommand executor — the in-process equivalent of `kubectl exec`,
// needing no external binary or kubeconfig. stdin/stdout/stderr are attached
// only when non-nil; a non-zero command exit returns an error. Each exec ends
// by execTimeout or the caller's deadline, whichever is sooner, so an exec into
// a hung pod returns.
func (s *SnapshotManager) podExec(ctx context.Context, podName string, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, s.execTimeout())
	defer cancel()
	if s.exec != nil {
		return s.exec(ctx, podName, command, stdin, stdout, stderr)
	}
	if s.clientset == nil {
		return fmt.Errorf("pod exec unavailable: no rest config")
	}
	req := s.clientset.CoreV1().RESTClient().Post().
		Resource("pods").Name(podName).Namespace(s.namespace).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Command: command,
			Stdin:   stdin != nil,
			Stdout:  stdout != nil,
			Stderr:  stderr != nil,
		}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(s.restConfig, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("init pod-exec executor: %w", err)
	}
	return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
}

// snapshotPath returns the path within the snapshots PVC for a tenant's workload.
func snapshotPath(tenantId, workloadName string) string {
	return fmt.Sprintf("/snapshots/%s/%s.tar.gz", tenantId, workloadName)
}

// snapshotSHAPath returns the path of the sidecar checksum for a snapshot.
func snapshotSHAPath(tenantId, workloadName string) string {
	return snapshotPath(tenantId, workloadName) + ".sha256"
}

// ExtractAndStore streams a tar.gz of overlayDirs from a running Pod into the
// snapshots PVC. The archive flows tenant pod -> operator -> helper pod through
// a pipe, so the operator holds one buffer whatever the size of the workspace.
// It is written to a .tmp file and moved into place with its checksum only once
// the stream completes, so a failed stream never replaces a good snapshot.
func (s *SnapshotManager) ExtractAndStore(ctx context.Context, podName, tenantId, workloadName string, overlayDirs []string) error {
	if len(overlayDirs) == 0 {
		return nil
	}
	if err := s.ensureHelperPod(ctx); err != nil {
		return fmt.Errorf("ensuring helper pod: %w", err)
	}

	path := snapshotPath(tenantId, workloadName)
	shaPath := snapshotSHAPath(tenantId, workloadName)
	dir := fmt.Sprintf("%s/%s", snapshotsMountPath, tenantId)

	pr, pw := io.Pipe()
	hasher := sha256.New()
	counted := &cappedWriter{w: io.MultiWriter(pw, hasher), max: s.maxArchiveBytes()}

	tarArgs := append([]string{"tar", "czf", "-", "-C", "/"}, stripLeadingSlashes(overlayDirs)...)
	var tarStderr bytes.Buffer
	tarDone := make(chan error, 1)
	go func() {
		err := s.podExec(ctx, podName, tarArgs, nil, counted, &tarStderr)
		// Closing the pipe with tar's result ends the helper's read.
		_ = pw.CloseWithError(err)
		tarDone <- err
	}()

	var writeStderr bytes.Buffer
	writeScript := fmt.Sprintf("set -e; mkdir -p %s; cat > %s.tmp", dir, path)
	writeErr := s.podExec(ctx, snapshotHelperPodName, []string{"sh", "-c", writeScript}, pr, nil, &writeStderr)
	// Closing the pipe with the helper's result ends tar's write, so the
	// goroutine always returns.
	_ = pr.CloseWithError(writeErr)
	tarErr := <-tarDone

	var streamErr error
	switch {
	case counted.exceeded:
		// Going over the cap fails both execs. Report the cap, because only it
		// says that retrying cannot help.
		streamErr = fmt.Errorf("%w: %s is over %d bytes", ErrSnapshotTooLarge, path, s.maxArchiveBytes())
	case tarErr != nil:
		streamErr = fmt.Errorf("extract overlay from pod %s: %w (stderr: %s)", podName, tarErr, tarStderr.String())
	case writeErr != nil:
		streamErr = fmt.Errorf("writing snapshot %s: %w (stderr: %s)", path, writeErr, writeStderr.String())
	}
	if streamErr != nil || counted.n == 0 {
		// Nothing to commit. Remove the .tmp file: a partial archive can be
		// gigabytes on the shared PVC.
		_ = s.podExec(ctx, snapshotHelperPodName, []string{"rm", "-f", path + ".tmp"}, nil, nil, nil)
		return streamErr
	}

	// Write the checksum sidecar and move both files into place. tenantId and
	// workloadName are CRD-validated names and the checksum is hex, so they are
	// safe in the shell line.
	sum := hex.EncodeToString(hasher.Sum(nil))
	commit := fmt.Sprintf("set -e; printf '%%s' %s > %s.tmp; mv %s.tmp %s; mv %s.tmp %s",
		sum, shaPath, path, path, shaPath, shaPath)
	var commitStderr bytes.Buffer
	if err := s.podExec(ctx, snapshotHelperPodName, []string{"sh", "-c", commit}, nil, nil, &commitStderr); err != nil {
		return fmt.Errorf("committing snapshot %s: %w (stderr: %s)", path, err, commitStderr.String())
	}
	return nil
}

// HasSnapshot checks whether a snapshot archive exists for the given tenant+workload.
func (s *SnapshotManager) HasSnapshot(ctx context.Context, tenantId, workloadName string) (bool, error) {
	if err := s.ensureHelperPod(ctx); err != nil {
		return false, fmt.Errorf("ensuring helper pod: %w", err)
	}
	path := snapshotPath(tenantId, workloadName)
	return s.fileExistsInPVC(ctx, path)
}

// InjectSnapshot streams a snapshot from the PVC into a running Pod and unpacks
// it there. The sha256 sidecar is checked inside the helper Pod before any byte
// reaches the tenant; a mismatch or missing sidecar fails the inject so the
// claim reconciler can retry. A missing or empty archive restores nothing.
func (s *SnapshotManager) InjectSnapshot(ctx context.Context, podName, tenantId, workloadName string) error {
	if err := s.ensureHelperPod(ctx); err != nil {
		return fmt.Errorf("ensuring helper pod: %w", err)
	}
	path := snapshotPath(tenantId, workloadName)
	shaPath := snapshotSHAPath(tenantId, workloadName)

	// 1. Verify in the helper Pod, where the archive is. The archive is then
	// streamed, so the operator could not hash it before tar starts writing.
	verify := fmt.Sprintf(
		"if [ ! -s '%s' ]; then echo empty; exit 0; fi; "+
			"if [ ! -f '%s' ]; then echo 'missing checksum sidecar' >&2; exit 1; fi; "+
			"want=$(cat '%s'); got=$(sha256sum '%s' | cut -d' ' -f1); "+
			"if [ \"$want\" != \"$got\" ]; then echo \"checksum mismatch: want $want got $got\" >&2; exit 1; fi; "+
			"echo ok",
		path, shaPath, shaPath, path)
	var vOut, vStderr bytes.Buffer
	if err := s.podExec(ctx, snapshotHelperPodName, []string{"sh", "-c", verify}, nil, &vOut, &vStderr); err != nil {
		return fmt.Errorf("verifying snapshot %s: %w (stderr: %s)", path, err, vStderr.String())
	}
	if strings.TrimSpace(vOut.String()) != "ok" {
		return nil // missing or empty: nothing to restore
	}

	// 2. Stream helper Pod -> operator -> tenant Pod through a pipe.
	// --no-same-owner + --no-same-permissions: skip restoring uid/gid/mode on
	// pre-existing directories (e.g. /workspace, /home/claude) that were created
	// by the container image with different perms. Without these flags, tar
	// fails with "Cannot utime / Cannot change mode: Operation not permitted".
	pr, pw := io.Pipe()
	var catStderr bytes.Buffer
	catDone := make(chan error, 1)
	go func() {
		err := s.podExec(ctx, snapshotHelperPodName, []string{"cat", path}, nil, pw, &catStderr)
		_ = pw.CloseWithError(err)
		catDone <- err
	}()

	var tarStderr bytes.Buffer
	injectErr := s.podExec(ctx, podName,
		[]string{"tar", "xzf", "-", "-C", "/", "--no-same-owner", "--no-same-permissions"},
		pr, nil, &tarStderr)
	_ = pr.CloseWithError(injectErr)
	catErr := <-catDone

	if injectErr != nil {
		return fmt.Errorf("inject snapshot into pod %s: %w (stderr: %s)", podName, injectErr, tarStderr.String())
	}
	if catErr != nil {
		return fmt.Errorf("reading snapshot %s: %w (stderr: %s)", path, catErr, catStderr.String())
	}
	return nil
}

// DeleteSnapshot removes a stored snapshot (archive + sidecar checksum) for a
// tenant+workload.
func (s *SnapshotManager) DeleteSnapshot(ctx context.Context, tenantId, workloadName string) error {
	if err := s.ensureHelperPod(ctx); err != nil {
		return fmt.Errorf("ensuring helper pod: %w", err)
	}
	path := snapshotPath(tenantId, workloadName)
	shaPath := snapshotSHAPath(tenantId, workloadName)

	var stderr bytes.Buffer
	// Ignore errors (file may not exist).
	_ = s.podExec(ctx, snapshotHelperPodName, []string{"rm", "-f", path, shaPath}, nil, nil, &stderr)
	return nil
}

// ensureSnapshotsPVC creates the shared snapshots PVC if it does not exist.
func (s *SnapshotManager) ensureSnapshotsPVC(ctx context.Context) error {
	var pvc corev1.PersistentVolumeClaim
	key := types.NamespacedName{Name: snapshotsPVCName, Namespace: s.namespace}
	if err := s.k8s.Get(ctx, key, &pvc); err == nil {
		return nil // already exists
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("checking snapshots PVC: %w", err)
	}

	pvc = corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotsPVCName,
			Namespace: s.namespace,
			Labels: map[string]string{
				LabelManaged: "true",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(snapshotsPVCSize),
				},
			},
		},
	}

	if err := s.k8s.Create(ctx, &pvc); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating snapshots PVC: %w", err)
	}
	return nil
}

// ensureHelperPod creates the long-running snapshot helper Pod if it does not exist.
// The helper Pod mounts the shared snapshots PVC and is used for all PVC file operations.
func (s *SnapshotManager) ensureHelperPod(ctx context.Context) error {
	// Ensure the PVC exists first.
	if err := s.ensureSnapshotsPVC(ctx); err != nil {
		return err
	}

	var pod corev1.Pod
	key := types.NamespacedName{Name: snapshotHelperPodName, Namespace: s.namespace}
	if err := s.k8s.Get(ctx, key, &pod); err == nil {
		// Pod exists. Check if it's running.
		if pod.Status.Phase == corev1.PodRunning {
			return nil
		}
		// If not running and not pending, delete and recreate.
		if pod.Status.Phase != corev1.PodPending {
			if err := s.k8s.Delete(ctx, &pod); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("deleting failed helper pod: %w", err)
			}
			// Fall through to create.
		} else {
			return nil // still starting up
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("checking helper pod: %w", err)
	}

	falseVal := false
	trueVal := true
	terminationGrace := int64(1)
	uid := int64(snapshotHelperUID)
	pod = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotHelperPodName,
			Namespace: s.namespace,
			Labels: map[string]string{
				LabelManaged: "true",
				"app":        "boilerhouse-snapshot-helper",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:    "helper",
					Image:   snapshotHelperImage,
					Command: []string{"sleep", "infinity"},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "snapshots",
							MountPath: snapshotsMountPath,
						},
					},
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: &falseVal,
						ReadOnlyRootFilesystem:   &trueVal,
						Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "snapshots",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: snapshotsPVCName,
						},
					},
				},
			},
			RestartPolicy:                 corev1.RestartPolicyAlways,
			AutomountServiceAccountToken:  &falseVal,
			TerminationGracePeriodSeconds: &terminationGrace,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &trueVal,
				RunAsUser:    &uid,
				RunAsGroup:   &uid,
				FSGroup:      &uid, // make /snapshots writable by UID 65534
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
		},
	}

	if err := s.k8s.Create(ctx, &pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating helper pod: %w", err)
	}
	return nil
}

// fileExistsInPVC checks if a file exists in the snapshots PVC via the helper Pod.
func (s *SnapshotManager) fileExistsInPVC(ctx context.Context, path string) (bool, error) {
	// Resolve existence via stdout ("yes"/"no") rather than the command's exit
	// code — remotecommand surfaces a non-zero exit as a typed error, but echoing
	// keeps this a plain success path. path is built from CRD-validated
	// DNS-safe names (safe to interpolate). Single-quote to be safe against
	// spaces.
	var out bytes.Buffer
	if err := s.podExec(ctx, snapshotHelperPodName,
		[]string{"sh", "-c", fmt.Sprintf("test -f '%s' && echo yes || echo no", path)},
		nil, &out, nil); err != nil {
		return false, err
	}
	return strings.TrimSpace(out.String()) == "yes", nil
}

// stripLeadingSlashes removes leading "/" from directory paths for use as tar arguments.
func stripLeadingSlashes(dirs []string) []string {
	result := make([]string, len(dirs))
	for i, d := range dirs {
		result[i] = strings.TrimPrefix(d, "/")
	}
	return result
}
