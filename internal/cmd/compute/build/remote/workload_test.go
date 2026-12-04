// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	computev1alpha "go.datum.net/compute/api/v1alpha"
)

func testSpec() BuilderSpec {
	return BuilderSpec{
		Name:      "build-1234",
		Nonce:     "n0nce",
		Image:     DefaultBuilderImage,
		PluginURL: "https://example.test/releases/v1.0.0/datumctl-compute_Linux_x86_64.tar.gz",
		PushRef:   testPushRef,
		BuildArgs: []string{"--file", testDockerfile, "--build-arg", "A=b c; rm -rf /"},
		Network:   testDefault,
		Location:  testLocation,
		Deadline:  time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
}

// builderContainer renders the test builder and returns it with its workload.
func builderContainer(t *testing.T) (*computev1alpha.Workload, computev1alpha.SandboxContainer) {
	t.Helper()
	w := BuilderWorkload(testSpec())
	rt := w.Spec.Template.Spec.Runtime
	if len(rt.Sandbox.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(rt.Sandbox.Containers))
	}
	return w, rt.Sandbox.Containers[0]
}

func TestBuilderWorkloadMetadata(t *testing.T) {
	w, c := builderContainer(t)
	if w.Name != "build-1234" || w.Namespace != testDefault || w.Labels[BuilderLabel] != builderLabelValue {
		t.Errorf("metadata = %s/%s %v", w.Namespace, w.Name, w.Labels)
	}
	if got := w.Annotations[DeadlineAnnotation]; got != testSpec().Deadline.UTC().Format(time.RFC3339) {
		t.Errorf("deadline annotation = %q", got)
	}
	rt := w.Spec.Template.Spec.Runtime
	if rt.Class != "general-purpose" || rt.Resources.InstanceType != "datumcloud-d1-standard-2" {
		t.Errorf("runtime = %q / %q", rt.Class, rt.Resources.InstanceType)
	}
	if c.Image != DefaultBuilderImage {
		t.Errorf("image = %q", c.Image)
	}
	if len(c.Ports) != 0 {
		t.Errorf("the builder declares ports %v; it must never be reachable from outside", c.Ports)
	}
}

func TestBuilderWorkloadSecurityContext(t *testing.T) {
	_, c := builderContainer(t)
	sc := c.SecurityContext
	if sc == nil || sc.AllowPrivilegeEscalation == nil || !*sc.AllowPrivilegeEscalation {
		t.Fatalf("allowPrivilegeEscalation must be true: %+v", sc)
	}
	if sc.SeccompProfile == nil || sc.SeccompProfile.Type != computev1alpha.SeccompProfileTypeUnconfined {
		t.Errorf("seccomp = %+v, want Unconfined", sc.SeccompProfile)
	}
	for _, want := range []computev1alpha.Capability{"SYS_ADMIN", "SYS_CHROOT", "SETFCAP", "MKNOD", "LEASE", "DAC_READ_SEARCH", "NET_RAW", "AUDIT_WRITE", "SYS_RESOURCE"} {
		if !slices.Contains(sc.Capabilities.Add, want) {
			t.Errorf("capability %s missing from %v", want, sc.Capabilities.Add)
		}
	}
	if len(sc.Capabilities.Add) != 20 {
		t.Errorf("%d capabilities, want the 20 that were proven to work", len(sc.Capabilities.Add))
	}
}

func TestBuilderWorkloadScript(t *testing.T) {
	_, c := builderContainer(t)
	script := c.Command[2]
	for _, want := range []string{
		"mount -o remount,rw /sys/fs/cgroup",
		"mount -t tmpfs -o size=3g tmpfs /var/lib/buildkit",
		"buildkitd --addr unix:///run/buildkit/buildkitd.sock",
		"tar xzf /ctx/context.tar.gz",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(script, "no-process-sandbox") {
		t.Error("script uses --oci-worker-no-process-sandbox, which only works rootless")
	}
	if strings.Contains(script, "sleep") && !strings.Contains(script, "idle()") {
		t.Error("the script must idle after finishing, or the platform restarts it and rebuilds")
	}
	// Idling must never end: an exit restarts the container, which rebuilds and
	// re-pushes, so an orphaned builder would loop.
	if !strings.Contains(script, "idle() { while :; do sleep") || regexp.MustCompile(`\bexit\b`).MatchString(script) {
		t.Error("idle must loop forever and the script must never exit")
	}
	// User-controlled values travel as args and env, never inside the script.
	if !slices.Equal(c.Args, testSpec().BuildArgs) {
		t.Errorf("args = %v", c.Args)
	}
	if strings.Contains(script, "rm -rf") || strings.Contains(script, "official/hello") {
		t.Error("user input was spliced into the script text")
	}
}

func TestBuilderWorkloadEnv(t *testing.T) {
	_, c := builderContainer(t)
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["PUSH_REF"] != testSpec().PushRef || env["DATUM_BUILD_NONCE"] != "n0nce" || env["PLUGIN_URL"] == "" {
		t.Errorf("env = %v", env)
	}
	for k := range env {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "password") || strings.Contains(lower, "token") || strings.Contains(lower, "auth") {
			t.Errorf("env %s looks like a credential", k)
		}
	}
}

func TestBuilderWorkloadPlacement(t *testing.T) {
	w, c := builderContainer(t)
	// The context ConfigMap is mounted at /ctx.
	vols := w.Spec.Template.Spec.Volumes
	if len(vols) != 1 || vols[0].ConfigMap == nil || vols[0].ConfigMap.Name != "build-1234-ctx" {
		t.Fatalf("volumes = %+v", vols)
	}
	if len(c.VolumeAttachments) != 1 || c.VolumeAttachments[0].Name != vols[0].Name || *c.VolumeAttachments[0].MountPath != "/ctx" {
		t.Errorf("volume attachments = %+v", c.VolumeAttachments)
	}
	// One replica, in the requested location, on the registry's network.
	p := w.Spec.Placements[0]
	if p.Locations[0].Name != testLocation || p.ScaleSettings.MinReplicas != 1 {
		t.Errorf("placement = %+v", p)
	}
	if got := w.Spec.Template.Spec.NetworkInterfaces[0].Network.Name; got != testDefault {
		t.Errorf("network = %q", got)
	}
}

func TestContextConfigMap(t *testing.T) {
	deadline := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cm := ContextConfigMap("build-1234", []byte("tarball"), deadline)
	if cm.Name != "build-1234-ctx" || cm.Namespace != testDefault || cm.Labels[BuilderLabel] != builderLabelValue {
		t.Errorf("metadata = %s/%s %v", cm.Namespace, cm.Name, cm.Labels)
	}
	if got := cm.Annotations[DeadlineAnnotation]; got != "2026-12-01T12:00:00Z" {
		t.Errorf("deadline annotation = %q", got)
	}
	if string(cm.BinaryData["context.tar.gz"]) != "tarball" {
		t.Errorf("binaryData = %v", cm.BinaryData)
	}
}

func TestParseMarker(t *testing.T) {
	const nonce = "abc123"
	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name string
		line string
		want Marker
		ok   bool
	}{
		{"result", "DATUM_REMOTE_BUILD_RESULT[abc123]=" + digest, Marker{"RESULT", digest}, true},
		{"error", "DATUM_REMOTE_BUILD_ERROR[abc123]=buildkitd did not start", Marker{"ERROR", "buildkitd did not start"}, true},
		{"trailing newline and spaces", "  DATUM_REMOTE_BUILD_RESULT[abc123]=" + digest + " \r", Marker{"RESULT", digest}, true},
		{"wrong nonce, as a Dockerfile step could print", "DATUM_REMOTE_BUILD_RESULT[guess]=" + digest, Marker{}, false},
		{"no nonce", "DATUM_REMOTE_BUILD_RESULT=" + digest, Marker{}, false},
		{"unrelated line", "#8 [build 4/4] RUN go build", Marker{}, false},
		{"marker in the middle of a line", "echo DATUM_REMOTE_BUILD_RESULT[abc123]=" + digest, Marker{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseMarker(tt.line, nonce)
			if ok != tt.ok || got != tt.want {
				t.Errorf("ParseMarker(%q) = %+v, %v; want %+v, %v", tt.line, got, ok, tt.want, tt.ok)
			}
		})
	}
}
