// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

const (
	testName   = "build-ab12"
	testNonce  = "ab12ab12"
	testNonce2 = "cd34cd34"
	testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, computev1alpha.AddToScheme, networkingv1alpha.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// events records the order of API calls and whether each delete still had a
// usable context.
type events struct {
	mu    sync.Mutex
	calls []string
	// deleteCtxErr is the context error seen by each delete.
	deleteCtxErr []error
	// createDelay slows every create, to model a slow setup.
	createDelay time.Duration
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, s)
}

func newClient(t *testing.T, ev *events, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				ev.add(fmt.Sprintf("create %T/%s", obj, obj.GetName()))
				if ev.createDelay > 0 {
					time.Sleep(ev.createDelay)
				}
				return c.Create(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				ev.add(fmt.Sprintf("delete %T/%s", obj, obj.GetName()))
				ev.mu.Lock()
				ev.deleteCtxErr = append(ev.deleteCtxErr, ctx.Err())
				ev.mu.Unlock()
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
}

func exists(t *testing.T, c client.Client, obj client.Object, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: testDefault, Name: name}, obj)
	if err != nil && !k8serrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func contextDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, testDockerfile), []byte(testDockerfileBody), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testOptions(t *testing.T) Options {
	return Options{
		ContextDir: contextDir(t),
		Dockerfile: testDockerfile,
		Target: Target{
			PushRef:    testPushRef,
			PublicRepo: "plenty-long.datumproxy.net/official/hello",
			Network:    testDefault,
			Location:   testLocation,
		},
		Image:   DefaultBuilderImage,
		Timeout: 5 * time.Second,
	}
}

func newRunner(c client.Client, status *bytes.Buffer, follow FollowFunc) *Runner {
	return &Runner{Kube: c, Follow: follow, Status: status, NewID: func() string { return "ab12" }, Now: time.Now}
}

// scripted returns a follower that emits lines, then waits for ctx.
func scripted(lines ...string) FollowFunc {
	return func(ctx context.Context, _ string, _ time.Time, emit func(string)) error {
		for _, l := range lines {
			emit(l)
		}
		<-ctx.Done()
		return nil
	}
}

func assertCleaned(t *testing.T, c client.Client) {
	t.Helper()
	if exists(t, c, &computev1alpha.Workload{}, testName) {
		t.Error("the builder workload was left behind")
	}
	if exists(t, c, &corev1.ConfigMap{}, testName+"-ctx") {
		t.Error("the context ConfigMap was left behind")
	}
}

func TestRunSuccess(t *testing.T) {
	ev := &events{}
	c := newClient(t, ev)
	var status bytes.Buffer
	r := newRunner(c, &status, scripted(
		"==> starting buildkitd",
		"buildkitd: time=... level=info msg=\"running server\"",
		"#8 [build 4/4] RUN go build",
		"DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest,
	))

	ref, err := r.Run(context.Background(), testOptions(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := "plenty-long.datumproxy.net/official/hello@" + testDigest; ref != want {
		t.Errorf("ref = %q, want the public repository pinned by digest %q", ref, want)
	}
	assertCleaned(t, c)

	// The ConfigMap exists before the workload that mounts it; deletion
	// removes both.
	want := []string{
		"create *v1.ConfigMap/" + testName + "-ctx",
		"create *v1alpha.Workload/" + testName,
		"delete *v1alpha.Workload/" + testName,
		"delete *v1.ConfigMap/" + testName + "-ctx",
	}
	if strings.Join(ev.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(ev.calls, "\n"), strings.Join(want, "\n"))
	}

	out := status.String()
	if !strings.Contains(out, "#8 [build 4/4] RUN go build") {
		t.Errorf("the builder's output wasn't relayed:\n%s", out)
	}
	if strings.Contains(out, "buildkitd:") {
		t.Errorf("buildkitd's own log shouldn't show without --verbose:\n%s", out)
	}
	if strings.Contains(out, "DATUM_REMOTE_BUILD_") {
		t.Errorf("a marker leaked to the user:\n%s", out)
	}
}

func TestRunVerboseShowsBuildkitd(t *testing.T) {
	c := newClient(t, &events{})
	var status bytes.Buffer
	r := newRunner(c, &status, scripted("buildkitd: running", "DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest))
	opts := testOptions(t)
	opts.Verbose = true
	if _, err := r.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status.String(), "buildkitd: running") {
		t.Errorf("--verbose should show buildkitd's lines:\n%s", status.String())
	}
}

func TestRunBuilderError(t *testing.T) {
	c := newClient(t, &events{})
	r := newRunner(c, &bytes.Buffer{}, scripted(
		"#5 ERROR: process \"/bin/sh -c go build\" did not complete successfully",
		"DATUM_REMOTE_BUILD_ERROR["+testNonce+"]=datumctl compute build exited with status 1",
	))
	_, err := r.Run(context.Background(), testOptions(t))
	if err == nil || !strings.Contains(err.Error(), "exited with status 1") {
		t.Fatalf("err = %v, want the builder's error", err)
	}
	assertCleaned(t, c)
}

func TestRunIgnoresForgedMarkers(t *testing.T) {
	c := newClient(t, &events{})
	r := newRunner(c, &bytes.Buffer{}, scripted(
		"DATUM_REMOTE_BUILD_RESULT[guess]=sha256:"+strings.Repeat("f", 64), // printed by a RUN step
		"DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest,
	))
	ref, err := r.Run(context.Background(), testOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ref, testDigest) {
		t.Errorf("ref = %q, took the forged digest", ref)
	}
}

func TestRunRejectsMalformedDigest(t *testing.T) {
	c := newClient(t, &events{})
	r := newRunner(c, &bytes.Buffer{}, scripted("DATUM_REMOTE_BUILD_RESULT["+testNonce+"]=latest"))
	if _, err := r.Run(context.Background(), testOptions(t)); err == nil || !strings.Contains(err.Error(), "isn't an image digest") {
		t.Fatalf("err = %v", err)
	}
	assertCleaned(t, c)
}

func TestRunLogStreamEndsEarly(t *testing.T) {
	c := newClient(t, &events{})
	r := newRunner(c, &bytes.Buffer{}, func(ctx context.Context, _ string, _ time.Time, emit func(string)) error {
		emit("==> starting buildkitd")
		return errors.New("logs API refused the query")
	})
	_, err := r.Run(context.Background(), testOptions(t))
	if err == nil || !strings.Contains(err.Error(), "logs API refused the query") {
		t.Fatalf("err = %v", err)
	}
	assertCleaned(t, c)
}

func TestRunStreamEndsWithoutError(t *testing.T) {
	c := newClient(t, &events{})
	r := newRunner(c, &bytes.Buffer{}, func(context.Context, string, time.Time, func(string)) error { return nil })
	if _, err := r.Run(context.Background(), testOptions(t)); err == nil || !strings.Contains(err.Error(), "log stream ended") {
		t.Fatalf("err = %v", err)
	}
	assertCleaned(t, c)
}

func TestRunTimeout(t *testing.T) {
	ev := &events{}
	c := newClient(t, ev)
	r := newRunner(c, &bytes.Buffer{}, scripted())
	opts := testOptions(t)
	opts.Timeout = 50 * time.Millisecond
	_, err := r.Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "didn't finish within") || !strings.Contains(err.Error(), "never logged") {
		t.Fatalf("err = %v, want a timeout that says the builder never logged", err)
	}
	assertCleaned(t, c)
	for _, e := range ev.deleteCtxErr {
		if e != nil {
			t.Errorf("a delete ran with a dead context: %v", e)
		}
	}
}

func TestRunCancelCleansUp(t *testing.T) {
	ev := &events{}
	c := newClient(t, ev)
	ctx, cancel := context.WithCancel(context.Background())
	r := newRunner(c, &bytes.Buffer{}, func(ctx context.Context, _ string, _ time.Time, emit func(string)) error {
		emit("==> building")
		cancel() // Ctrl-C
		<-ctx.Done()
		return nil
	})
	_, err := r.Run(ctx, testOptions(t))
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err = %v, want cancelled", err)
	}
	assertCleaned(t, c)
	if len(ev.deleteCtxErr) != 2 {
		t.Fatalf("deletes = %d, want 2", len(ev.deleteCtxErr))
	}
	for _, e := range ev.deleteCtxErr {
		if e != nil {
			t.Errorf("a delete ran with the cancelled context: %v", e)
		}
	}
}

func TestRunWorkloadCreateFailureRemovesConfigMap(t *testing.T) {
	ev := &events{}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*computev1alpha.Workload); ok {
					return errors.New("quota exceeded")
				}
				return c.Create(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				ev.add(fmt.Sprintf("delete %T/%s", obj, obj.GetName()))
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := newRunner(c, &bytes.Buffer{}, scripted())
	_, err := r.Run(context.Background(), testOptions(t))
	if err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("err = %v", err)
	}
	if exists(t, c, &corev1.ConfigMap{}, testName+"-ctx") {
		t.Error("the ConfigMap was left behind")
	}
	if len(ev.calls) != 1 || !strings.HasPrefix(ev.calls[0], "delete *v1.ConfigMap") {
		t.Errorf("calls = %v, want only the ConfigMap deleted", ev.calls)
	}
}

func TestRunKeepBuilder(t *testing.T) {
	c := newClient(t, &events{})
	var status bytes.Buffer
	r := newRunner(c, &status, scripted("DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest))
	opts := testOptions(t)
	opts.KeepBuilder = true
	if _, err := r.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, &computev1alpha.Workload{}, testName) || !exists(t, c, &corev1.ConfigMap{}, testName+"-ctx") {
		t.Error("--keep-builder should leave both objects")
	}
	for _, want := range []string{"datumctl compute destroy " + testName, "datumctl delete configmap " + testName + "-ctx"} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("status lacks the cleanup command %q:\n%s", want, status.String())
		}
	}
}

func TestRunContextTooLargeCreatesNothing(t *testing.T) {
	ev := &events{}
	c := newClient(t, ev)
	r := newRunner(c, &bytes.Buffer{}, scripted())
	opts := testOptions(t)
	big := make([]byte, 2<<20)
	rand.New(rand.NewSource(7)).Read(big) // random bytes don't compress
	if err := os.WriteFile(filepath.Join(opts.ContextDir, "blob.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := r.Run(context.Background(), opts)
	var tooLarge *ContextTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("err = %v, want *ContextTooLargeError", err)
	}
	if len(ev.calls) != 0 {
		t.Errorf("API calls before the size check: %v", ev.calls)
	}
}

func TestRunNeedsALocation(t *testing.T) {
	r := newRunner(newClient(t, &events{}), &bytes.Buffer{}, scripted())
	opts := testOptions(t)
	opts.Target.Location = ""
	if _, err := r.Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "--location") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunSweepsOnlyStaleBuilders(t *testing.T) {
	old := metav1.NewTime(time.Now().Add(-3 * time.Hour))
	fresh := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	labels := map[string]string{BuilderLabel: builderLabelValue}
	staleWL := &computev1alpha.Workload{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-old", Labels: labels, CreationTimestamp: old}}
	freshWL := &computev1alpha.Workload{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-fresh", Labels: labels, CreationTimestamp: fresh}}
	otherWL := &computev1alpha.Workload{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "api", CreationTimestamp: old}}
	staleCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-old-ctx", Labels: labels, CreationTimestamp: old}}
	c := newClient(t, &events{}, staleWL, freshWL, otherWL, staleCM)

	var status bytes.Buffer
	r := newRunner(c, &status, scripted("DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest))
	if _, err := r.Run(context.Background(), testOptions(t)); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, &computev1alpha.Workload{}, "build-old") || exists(t, c, &corev1.ConfigMap{}, "build-old-ctx") {
		t.Error("the stale builder and its context should be removed")
	}
	if !exists(t, c, &computev1alpha.Workload{}, "build-fresh") {
		t.Error("a recent builder may belong to a build in progress and must be kept")
	}
	if !exists(t, c, &computev1alpha.Workload{}, "api") {
		t.Error("an unlabelled workload must never be touched")
	}
}

// A build started with a --timeout longer than the fallback age is still
// running when a second build starts. The second build must leave it alone,
// and still remove one whose own deadline has passed.
func TestRunLeavesALongRunningBuildAlone(t *testing.T) {
	now := time.Now()
	started := metav1.NewTime(now.Add(-3 * time.Hour)) // older than staleAfter
	labels := map[string]string{BuilderLabel: builderLabelValue}
	annotate := func(deadline time.Time) map[string]string {
		return map[string]string{DeadlineAnnotation: deadline.UTC().Format(time.RFC3339)}
	}
	runningWL := &computev1alpha.Workload{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-running", Labels: labels,
		Annotations: annotate(now.Add(2 * time.Hour)), CreationTimestamp: started}}
	runningCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-running-ctx", Labels: labels,
		Annotations: annotate(now.Add(2 * time.Hour)), CreationTimestamp: started}}
	expiredWL := &computev1alpha.Workload{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-expired", Labels: labels,
		Annotations: annotate(now.Add(-time.Minute)), CreationTimestamp: metav1.NewTime(now.Add(-time.Hour))}}
	expiredCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testDefault, Name: "build-expired-ctx", Labels: labels,
		Annotations: annotate(now.Add(-time.Minute)), CreationTimestamp: metav1.NewTime(now.Add(-time.Hour))}}
	c := newClient(t, &events{}, runningWL, runningCM, expiredWL, expiredCM)

	var status bytes.Buffer
	r := newRunner(c, &status, scripted("DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest))
	if _, err := r.Run(context.Background(), testOptions(t)); err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, &computev1alpha.Workload{}, "build-running") || !exists(t, c, &corev1.ConfigMap{}, "build-running-ctx") {
		t.Error("starting a second build removed a build that is still within its own deadline")
	}
	if exists(t, c, &computev1alpha.Workload{}, "build-expired") || exists(t, c, &corev1.ConfigMap{}, "build-expired-ctx") {
		t.Error("a build past its own deadline should be removed")
	}
}

// A build's deadline covers its --timeout, so a long timeout is recorded.
func TestRunRecordsTheBuildDeadline(t *testing.T) {
	c := newClient(t, &events{})
	opts := testOptions(t)
	opts.Timeout = 3 * time.Hour
	opts.KeepBuilder = true
	var status bytes.Buffer
	r := newRunner(c, &status, scripted("DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest))
	if _, err := r.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	var w computev1alpha.Workload
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testDefault, Name: "build-ab12"}, &w); err != nil {
		t.Fatal(err)
	}
	deadline, err := time.Parse(time.RFC3339, w.Annotations[DeadlineAnnotation])
	if err != nil {
		t.Fatalf("deadline annotation %q: %v", w.Annotations[DeadlineAnnotation], err)
	}
	if got := time.Until(deadline); got < 3*time.Hour {
		t.Errorf("deadline is %s away, want at least the 3h timeout", got)
	}
}

// --timeout starts before setup, so slow setup uses up the build's time
// instead of extending it past the deadline later runs read, and a second build
// started the moment the first one's wait ends leaves it alone.
func TestRunCountsSlowSetupAgainstTheTimeout(t *testing.T) {
	const (
		timeout = time.Second
		delay   = 400 * time.Millisecond // two creates: 800ms of setup
	)
	c := newClient(t, &events{createDelay: delay})
	opts := testOptions(t)
	opts.Timeout = timeout
	opts.KeepBuilder = true

	var status bytes.Buffer
	first := newRunner(c, &status, scripted()) // never reports a result
	began := time.Now()
	_, err := first.Run(context.Background(), opts)
	elapsed := time.Since(began)
	ended := time.Now()
	if err == nil || !strings.Contains(err.Error(), "didn't finish") {
		t.Fatalf("err = %v, want the timeout", err)
	}
	if elapsed > timeout+delay {
		t.Errorf("the build ran %s with %s of setup, past its %s timeout: setup must count against it", elapsed, 2*delay, timeout)
	}

	var w computev1alpha.Workload
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testDefault, Name: "build-ab12"}, &w); err != nil {
		t.Fatal(err)
	}
	deadline, err := time.Parse(time.RFC3339, w.Annotations[DeadlineAnnotation])
	if err != nil {
		t.Fatal(err)
	}
	if deadline.Before(began.Add(timeout + cleanupTimeout).Truncate(time.Second)) {
		t.Errorf("deadline %s is before the build's own timeout and cleanup", deadline)
	}
	if abandoned(&w, ended) {
		t.Error("the build counts as abandoned the moment its wait ended")
	}

	second := &Runner{Kube: c, Follow: scripted("DATUM_REMOTE_BUILD_RESULT[" + testNonce2 + "]=" + testDigest),
		Status: &status, NewID: func() string { return "cd34" }, Now: func() time.Time { return ended }}
	opts2 := testOptions(t)
	if _, err := second.Run(context.Background(), opts2); err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, &computev1alpha.Workload{}, "build-ab12") || !exists(t, c, &corev1.ConfigMap{}, "build-ab12-ctx") {
		t.Error("starting a second build removed the first while it was within its deadline")
	}
}

// What a build uploads honors the ignore file of the Dockerfile it builds.
func TestRunUploadHonorsTheDockerfileIgnoreFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		testProdDockerfile: testDockerfileBody,
		testProdIgnore:     testSecretFile + "\n",
		testDockerignore:   "other.txt\n",
		testSecretFile:     testSecretBody,
		testOtherFile:      "kept: the root ignore file does not apply",
		testMainGo:         testMainGoBody,
	})
	c := newClient(t, &events{})
	opts := testOptions(t)
	opts.ContextDir = dir
	opts.Dockerfile = testProdDockerfile
	opts.KeepBuilder = true
	var status bytes.Buffer
	r := newRunner(c, &status, scripted("DATUM_REMOTE_BUILD_RESULT["+testNonce+"]="+testDigest))
	if _, err := r.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testDefault, Name: "build-ab12-ctx"}, &cm); err != nil {
		t.Fatal(err)
	}
	got := untar(t, cm.BinaryData[contextKey])
	if _, ok := got[testSecretFile]; ok {
		t.Error("secret.env was uploaded despite Dockerfile.prod.dockerignore")
	}
	for _, want := range []string{testProdDockerfile, testProdIgnore, testOtherFile, testMainGo} {
		if _, ok := got[want]; !ok {
			t.Errorf("%s missing from the upload; got %v", want, slices.Sorted(maps.Keys(got)))
		}
	}
}

func TestBuilderArgs(t *testing.T) {
	opts := testOptions(t)
	opts.BuildArgs = []string{"A=1", "B=two words"}
	opts.Stage = "prod"
	opts.Analyze = true
	got := strings.Join(builderArgs(opts), "|")
	want := "--file|Dockerfile|--build-arg|A=1|--build-arg|B=two words|--target|prod|--analyze|--insecure-registry|reg-default-us-central-1-0.instances.datum.internal:5000"
	if got != want {
		t.Errorf("args = %s\nwant   %s", got, want)
	}
}
