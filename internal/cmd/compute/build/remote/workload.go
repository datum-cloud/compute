// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/cmd/compute/util"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
)

const (
	// DefaultBuilderImage is the BuildKit the builder runs when the user
	// doesn't pick one. It matches the BuildKit client the plugin links, so the
	// two always speak the same protocol.
	DefaultBuilderImage = "docker.io/moby/buildkit:v0.31.2"

	// BuilderLabel marks the workloads and ConfigMaps this command creates, so
	// leftovers from an interrupted run can be found and removed.
	BuilderLabel = "datum.net/remote-build"

	// builderLabelValue is the value of BuilderLabel.
	builderLabelValue = "true"

	// DeadlineAnnotation holds the RFC 3339 time after which a builder and its
	// context are abandoned, set from the build's own timeout. Cleanup of
	// leftovers waits for it, so a build with a long --timeout is never swept
	// while it can still finish.
	DeadlineAnnotation = "datum.net/remote-build-deadline"

	// instanceType is the builder's instance type: 2 vCPUs and about 3.9 GiB of
	// memory, of which the build cache can use 3 GiB.
	instanceType = "datumcloud-d1-standard-2"

	containerName = "builder"
	volumeName    = "build-context"
	contextMount  = "/ctx"
	contextKey    = "context.tar.gz"

	// MarkerPrefix starts every line the builder script prints for this
	// command; see ParseMarker.
	MarkerPrefix = "DATUM_REMOTE_BUILD_"
)

// builderCapabilities are the Linux capabilities a rootful buildkitd needs to
// run RUN steps in its default process sandbox. Observed to work on the
// general-purpose class; SYS_CHROOT in particular is not in that class's
// default set, and without it every RUN step fails in setns.
var builderCapabilities = []computev1alpha.Capability{
	"SYS_ADMIN", "NET_ADMIN", "MKNOD", "SETFCAP", "SYS_PTRACE", "CHOWN",
	"DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "SETPCAP",
	"NET_BIND_SERVICE", "SYS_CHROOT", "NET_RAW", "AUDIT_WRITE",
	"DAC_READ_SEARCH", "SYS_RESOURCE", "LEASE",
}

// builderScript runs inside the builder container as `sh -c script name args...`,
// so the args are the datumctl-compute build flags in "$@". Everything that
// varies is passed in the environment or as args and never spliced into the
// script text, so no user input is ever parsed as shell.
//
// It always ends by idling, and never exits on its own: the plugin reads the
// result from the log and then deletes the workload. Exiting would make the
// platform restart the container and run the whole build again, so a builder
// orphaned by a killed client would rebuild and re-push forever. An idle
// orphan only waits to be swept by a later --remote run (see staleAfter).
const builderScript = `
N="$DATUM_BUILD_NONCE"
idle() { while :; do sleep 3600; done; }
fail() { echo "${DATUM_BUILD_PREFIX}ERROR[$N]=$1"; idle; }

echo "==> starting buildkitd"
mount -o remount,rw /sys/fs/cgroup 2>/dev/null || echo "warning: could not remount /sys/fs/cgroup read-write"
mkdir -p /var/lib/buildkit && mount -t tmpfs -o size=3g tmpfs /var/lib/buildkit || fail "could not mount the build cache"
(buildkitd --addr unix:///run/buildkit/buildkitd.sock 2>&1 | sed 's/^/buildkitd: /') &
i=0
until buildctl --addr unix:///run/buildkit/buildkitd.sock debug workers >/dev/null 2>&1; do
  i=$((i+1)); [ "$i" -gt 90 ] && fail "buildkitd did not start within 90s"; sleep 1
done

if ! command -v datumctl-compute >/dev/null 2>&1; then
  [ -n "$PLUGIN_URL" ] || fail "the builder image has no datumctl-compute and no download URL was given"
  echo "==> downloading datumctl-compute"
  mkdir -p /tmp/plugin && cd /tmp/plugin || fail "could not create /tmp/plugin"
  archive="${PLUGIN_URL##*/}"
  wget -q -O "$archive" "$PLUGIN_URL" || fail "could not download $PLUGIN_URL"
  wget -q -O checksums.txt "${PLUGIN_URL%/*}/checksums.txt" || fail "could not download the release checksums"
  grep " $archive\$" checksums.txt | sha256sum -c - >/dev/null 2>&1 || fail "the downloaded datumctl-compute does not match the release checksum"
  tar xzf "$archive" datumctl-compute || fail "could not unpack $archive"
  PATH="/tmp/plugin:$PATH"
fi

echo "==> unpacking the build context"
mkdir -p /work && tar xzf /ctx/` + contextKey + ` -C /work || fail "could not unpack the build context"
cd /work || fail "could not enter the build context"

echo "==> building"
datumctl-compute build --buildkit-host unix:///run/buildkit/buildkitd.sock --output "$PUSH_REF" --push "$@" >/tmp/build.log 2>&1 &
pid=$!
tail -f /tmp/build.log &
tailpid=$!
wait "$pid"
rc=$?
sleep 1
kill "$tailpid" 2>/dev/null
[ "$rc" -eq 0 ] || fail "datumctl compute build exited with status $rc"

digest=$(sed -n 's/^Pushed .*@\(sha256:[0-9a-f]\{64\}\))$/\1/p' /tmp/build.log | tail -n 1)
[ -n "$digest" ] || fail "the build finished but its pushed digest could not be read"
echo "${DATUM_BUILD_PREFIX}RESULT[$N]=$digest"
idle
`

// ConfigMapName and the Workload share an ID, so one is findable from the other.
func configMapName(id string) string { return id + "-ctx" }

// BuilderSpec is everything that shapes the builder workload.
type BuilderSpec struct {
	// Name is the workload's name; its ConfigMap is named after it.
	Name string
	// Nonce authenticates the builder's marker lines; see ParseMarker.
	Nonce string
	// Image is the builder image.
	Image string
	// PluginURL is a release archive of datumctl-compute to download when the
	// image doesn't contain one. Empty when the image has it.
	PluginURL string
	// PushRef is where the builder pushes the image, on the project network.
	PushRef string
	// BuildArgs are the flags passed on to datumctl-compute build.
	BuildArgs []string
	Network   string
	Location  string
	// Deadline is when the build is abandoned: its start plus its timeout and
	// the time cleanup needs. It is recorded in DeadlineAnnotation.
	Deadline time.Time
}

// ContextConfigMap holds the packed build context.
func ContextConfigMap(name string, tarball []byte, deadline time.Time) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   util.ResourceNamespace,
			Name:        configMapName(name),
			Labels:      map[string]string{BuilderLabel: builderLabelValue},
			Annotations: map[string]string{DeadlineAnnotation: deadline.UTC().Format(time.RFC3339)},
		},
		BinaryData: map[string][]byte{contextKey: tarball},
	}
}

// BuilderWorkload renders the single-use builder: a general-purpose workload
// with one replica and no HTTP port, so it's never published on the internet.
// It is a full Workload because the flag-driven deploy has no way to set
// securityContext, args or volumes.
func BuilderWorkload(spec BuilderSpec) *computev1alpha.Workload {
	yes := true
	mount := contextMount

	args := slices.Clone(spec.BuildArgs)
	container := computev1alpha.SandboxContainer{
		Name:    containerName,
		Image:   spec.Image,
		Command: []string{"sh", "-c", builderScript, "datumctl-build"},
		Args:    args,
		Env: []corev1.EnvVar{
			{Name: "DATUM_BUILD_NONCE", Value: spec.Nonce},
			{Name: "DATUM_BUILD_PREFIX", Value: MarkerPrefix},
			{Name: "PUSH_REF", Value: spec.PushRef},
			{Name: "PLUGIN_URL", Value: spec.PluginURL},
		},
		VolumeAttachments: []computev1alpha.VolumeAttachment{{Name: volumeName, MountPath: &mount}},
		SecurityContext: &computev1alpha.SandboxSecurityContext{
			AllowPrivilegeEscalation: &yes,
			SeccompProfile:           &computev1alpha.SandboxSeccompProfile{Type: computev1alpha.SeccompProfileTypeUnconfined},
			Capabilities:             &computev1alpha.SandboxCapabilities{Add: builderCapabilities},
		},
	}

	return &computev1alpha.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   util.ResourceNamespace,
			Name:        spec.Name,
			Labels:      map[string]string{BuilderLabel: builderLabelValue},
			Annotations: map[string]string{DeadlineAnnotation: spec.Deadline.UTC().Format(time.RFC3339)},
		},
		Spec: computev1alpha.WorkloadSpec{
			Template: computev1alpha.InstanceTemplateSpec{
				Spec: computev1alpha.InstanceSpec{
					Runtime: computev1alpha.InstanceRuntimeSpec{
						Class:     "general-purpose",
						Resources: computev1alpha.InstanceRuntimeResources{InstanceType: instanceType},
						Sandbox:   &computev1alpha.SandboxRuntime{Containers: []computev1alpha.SandboxContainer{container}},
					},
					NetworkInterfaces: []computev1alpha.InstanceNetworkInterface{{
						Name:          "eth0",
						Network:       networkingv1alpha.NetworkRef{Name: spec.Network},
						IPFamilies:    []networkingv1alpha.IPFamily{networkingv1alpha.IPv6Protocol},
						ReclaimPolicy: networkingv1alpha.NetworkInterfaceReclaimPolicyDelete,
					}},
					Volumes: []computev1alpha.InstanceVolume{{
						Name: volumeName,
						VolumeSource: computev1alpha.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: configMapName(spec.Name)},
							},
						},
					}},
				},
			},
			Placements: []computev1alpha.WorkloadPlacement{{
				Name:          "default",
				Locations:     []locationsv1alpha1.LocationReference{{Name: spec.Location}},
				ScaleSettings: computev1alpha.HorizontalScaleSettings{MinReplicas: 1},
			}},
		},
	}
}

// Marker is one line the builder script prints for this command.
type Marker struct {
	// Kind is "RESULT" or "ERROR".
	Kind  string
	Value string
}

// ParseMarker reports whether line is a marker for the build with this nonce,
// and which. The nonce is known only to this run, so output from the user's own
// build steps can't pass for a result.
func ParseMarker(line, nonce string) (Marker, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), MarkerPrefix)
	if !ok {
		return Marker{}, false
	}
	for _, kind := range []string{"RESULT", "ERROR"} {
		head := fmt.Sprintf("%s[%s]=", kind, nonce)
		if value, ok := strings.CutPrefix(rest, head); ok {
			return Marker{Kind: kind, Value: value}, true
		}
	}
	return Marker{}, false
}
