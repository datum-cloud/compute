// SPDX-License-Identifier: AGPL-3.0-only

// Package remote builds a Dockerfile on a throwaway builder workload in the
// user's Datum project, so "datumctl compute build --remote" needs nothing on
// the laptop but datumctl.
//
// The flow: pack the build context into a ConfigMap, start a single-use
// general-purpose workload that runs BuildKit and the compute plugin, which
// builds the image and pushes it to a registry on the project's private
// network, read the result from the builder's log, and delete everything.
package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/cmd/compute/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DefaultTimeout bounds a whole remote build, from packing the context to
	// reading the result.
	DefaultTimeout = 15 * time.Minute

	// staleAfter is how old a leftover builder that carries no deadline
	// annotation must be before a later run removes it. Builders this command
	// creates always carry one, and it takes precedence: see abandoned.
	staleAfter = 2 * time.Hour

	// quietAfter is how long to wait without a single log line before telling
	// the user the builder is still starting.
	quietAfter = 90 * time.Second

	cleanupTimeout = 30 * time.Second

	// deadlineSlack is added to a build's timeout and cleanup time before its
	// objects count as abandoned, so clock differences between machines can't
	// make a later run delete a build that is just finishing.
	deadlineSlack = 5 * time.Minute
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// FollowFunc streams the log lines of a workload's instances from since until
// ctx is done.
type FollowFunc func(ctx context.Context, workload string, since time.Time, emit func(line string)) error

// Options describe one remote build.
type Options struct {
	ContextDir string
	// Dockerfile is the Dockerfile's path relative to ContextDir.
	Dockerfile string
	// BuildArgs are KEY=VALUE pairs for the Dockerfile's ARGs.
	BuildArgs []string
	// Stage is the Dockerfile stage to build; empty builds the last one.
	Stage   string
	Analyze bool

	Target Target
	// Location overrides the location the builder runs in, which is otherwise
	// the registry's.
	Location string
	// Image is the builder image. PluginURL is the release archive the builder
	// downloads when the image doesn't carry datumctl-compute itself.
	Image     string
	PluginURL string

	Timeout     time.Duration
	KeepBuilder bool
	// Verbose also shows buildkitd's own log lines.
	Verbose bool
}

// Runner holds what a build needs from the outside world.
type Runner struct {
	Kube   client.Client
	Follow FollowFunc
	// Status receives progress and the builder's output.
	Status io.Writer

	// NewID returns a fresh, unique suffix. Tests fix it.
	NewID func() string
	Now   func() time.Time
}

// Run builds, and returns the pushed image pinned by digest under its public
// repository. The builder and its ConfigMap are deleted before it returns,
// whatever the outcome, unless opts.KeepBuilder is set.
func (r *Runner) Run(ctx context.Context, opts Options) (string, error) {
	if r.NewID == nil {
		r.NewID = randomID
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	location := opts.Location
	if location == "" {
		location = opts.Target.Location
	}
	if location == "" {
		return "", errors.New("pass --location to say where the builder runs, for example --location us-central-1")
	}
	network := opts.Target.Network
	if network == "" {
		network = "default"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	// One clock for the whole build. --timeout covers everything from here on,
	// including packing, cleanup of leftovers and creating the objects, and the
	// deadline recorded on the objects derives from the same start. A slow setup
	// therefore eats into the build's time and can never push the build past the
	// deadline a later run reads. Cleanup runs on its own context after this one
	// ends.
	start := r.Now()
	ctx, cancelBuild := context.WithTimeout(ctx, timeout)
	defer cancelBuild()
	deadline := start.Add(timeout + cleanupTimeout + deadlineSlack)

	tarball, err := PackContext(opts.ContextDir, opts.Dockerfile, MaxContextBytes)
	if err != nil {
		return "", err
	}

	name := "build-" + r.NewID()
	nonce := r.NewID() + r.NewID()
	spec := BuilderSpec{
		Name:      name,
		Nonce:     nonce,
		Image:     opts.Image,
		PluginURL: opts.PluginURL,
		PushRef:   opts.Target.PushRef,
		BuildArgs: builderArgs(opts),
		Network:   network,
		Location:  location,
		Deadline:  deadline,
	}

	r.sweepStale(ctx, name)

	// Everything from here on is cleaned up, on every path out.
	configMap := ContextConfigMap(name, tarball, deadline)
	workload := BuilderWorkload(spec)
	created := struct{ configMap, workload bool }{}
	defer func() {
		if opts.KeepBuilder {
			fmt.Fprintf(r.Status, "Keeping the builder %q and its ConfigMap %q. Read its log with\n  datumctl compute logs %s\nand remove both when you're done:\n  datumctl compute destroy %s\n  datumctl delete configmap %s\n",
				name, configMap.Name, name, name, configMap.Name)
			return
		}
		r.cleanup(workload, created.workload, configMap, created.configMap)
	}()

	fmt.Fprintf(r.Status, "Remote build %s in %s (context %s)\n", name, location, humanBytes(int64(len(tarball))))
	if err := r.Kube.Create(ctx, configMap); err != nil {
		return "", fmt.Errorf("creating the build context ConfigMap: %w", err)
	}
	created.configMap = true

	logSince := r.Now()
	if err := r.Kube.Create(ctx, workload); err != nil {
		return "", fmt.Errorf("creating the builder workload: %w", err)
	}
	created.workload = true
	fmt.Fprintln(r.Status, "Builder created, waiting for it to start...")

	digest, err := r.await(ctx, name, nonce, logSince.Add(-5*time.Second), timeout, opts.Verbose)
	if err != nil {
		return "", err
	}
	return opts.Target.PublicRepo + "@" + digest, nil
}

type outcome struct {
	digest string
	err    error
}

// await follows the builder's log until it prints a result or an error, or
// ctx ends. ctx carries the build's deadline, which Run started before setup;
// timeout is only used to word the error.
func (r *Runner) await(ctx context.Context, name, nonce string, since time.Time, timeout time.Duration, verbose bool) (string, error) {
	followCtx, stopFollow := context.WithCancel(ctx)
	defer stopFollow()

	var lines atomic.Int64
	done := make(chan outcome, 1)
	finish := func(o outcome) {
		select {
		case done <- o:
		default:
		}
	}

	followErr := make(chan error, 1)
	go func() {
		followErr <- r.Follow(followCtx, name, since, func(line string) {
			lines.Add(1)
			if m, ok := ParseMarker(line, nonce); ok {
				switch m.Kind {
				case "RESULT":
					if !digestPattern.MatchString(m.Value) {
						finish(outcome{err: fmt.Errorf("the builder reported a result that isn't an image digest: %q", m.Value)})
						return
					}
					finish(outcome{digest: m.Value})
				case "ERROR":
					finish(outcome{err: fmt.Errorf("the remote build failed: %s", m.Value)})
				}
				return
			}
			if !verbose && strings.HasPrefix(line, "buildkitd: ") {
				return
			}
			fmt.Fprintf(r.Status, "  | %s\n", line)
		})
	}()

	quiet := time.NewTimer(quietAfter)
	defer quiet.Stop()
	for {
		select {
		case o := <-done:
			return o.digest, o.err
		case err := <-followErr:
			// The follower ends on its own only for an error it can't retry.
			select {
			case o := <-done:
				return o.digest, o.err
			default:
			}
			if err == nil {
				err = errors.New("the log stream ended")
			}
			return "", fmt.Errorf("reading the builder's log: %w", err)
		case <-quiet.C:
			if lines.Load() == 0 {
				fmt.Fprintf(r.Status, "Still waiting for the builder's first log line. If this takes long, check it with: datumctl compute instances --workload %s\n", name)
			}
		case <-ctx.Done():
			// A result that arrived with the timeout still counts.
			select {
			case o := <-done:
				return o.digest, o.err
			default:
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				hint := ""
				if lines.Load() == 0 {
					hint = fmt.Sprintf(" The builder never logged anything; check it with: datumctl compute instances --workload %s.", name)
				}
				return "", fmt.Errorf("the remote build didn't finish within %s.%s Raise --timeout if the build is just slow", timeout, hint)
			}
			return "", errors.New("the remote build was cancelled")
		}
	}
}

// cleanup deletes what the build created. It uses its own context, because
// the build's is cancelled on Ctrl-C and on timeout, which is when cleanup
// matters most.
func (r *Runner) cleanup(workload *computev1alpha.Workload, haveWorkload bool, configMap *corev1.ConfigMap, haveConfigMap bool) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if haveWorkload {
		if err := r.Kube.Delete(ctx, workload); err != nil && !k8serrors.IsNotFound(err) {
			fmt.Fprintf(r.Status, "warning: could not delete the builder: %v\nRemove it with: datumctl compute destroy %s\n", err, workload.Name)
		}
	}
	if haveConfigMap {
		if err := r.Kube.Delete(ctx, configMap); err != nil && !k8serrors.IsNotFound(err) {
			fmt.Fprintf(r.Status, "warning: could not delete the build context: %v\nRemove it with: datumctl delete configmap %s\n", err, configMap.Name)
		}
	}
}

// sweepStale removes builders and contexts that an earlier run left behind,
// for example when the laptop lost power mid-build. A builder is only removed
// once it is abandoned, never while it is still within its own build's
// deadline. Failures are ignored: it is housekeeping, and must never stop a
// build.
func (r *Runner) sweepStale(ctx context.Context, current string) {
	match := client.MatchingLabels{BuilderLabel: builderLabelValue}
	now := r.Now()
	removed := 0

	var workloads computev1alpha.WorkloadList
	if err := r.Kube.List(ctx, &workloads, client.InNamespace(util.ResourceNamespace), match); err == nil {
		for i := range workloads.Items {
			w := &workloads.Items[i]
			if w.Name != current && abandoned(w, now) && r.Kube.Delete(ctx, w) == nil {
				removed++
			}
		}
	}
	var configMaps corev1.ConfigMapList
	if err := r.Kube.List(ctx, &configMaps, client.InNamespace(util.ResourceNamespace), match); err == nil {
		for i := range configMaps.Items {
			c := &configMaps.Items[i]
			if c.Name != configMapName(current) && abandoned(c, now) {
				_ = r.Kube.Delete(ctx, c)
			}
		}
	}
	if removed > 0 {
		fmt.Fprintf(r.Status, "Removed %d builder(s) left over from earlier remote builds.\n", removed)
	}
}

// abandoned reports whether a builder or context left by an earlier run can no
// longer be in use. The deadline its build recorded decides: another build may
// have been started with a long --timeout and still be running. Only an object
// with no readable deadline falls back to its age.
func abandoned(obj metav1.Object, now time.Time) bool {
	if raw, ok := obj.GetAnnotations()[DeadlineAnnotation]; ok {
		if deadline, err := time.Parse(time.RFC3339, raw); err == nil {
			return now.After(deadline)
		}
	}
	return obj.GetCreationTimestamp().Time.Before(now.Add(-staleAfter))
}

// builderArgs are the flags the builder passes to "datumctl compute build".
func builderArgs(opts Options) []string {
	args := []string{"--file", opts.Dockerfile}
	for _, a := range opts.BuildArgs {
		args = append(args, "--build-arg", a)
	}
	if opts.Stage != "" {
		args = append(args, "--target", opts.Stage)
	}
	if opts.Analyze {
		args = append(args, "--analyze")
	}
	if host := registryHost(opts.Target.PushRef); host != "" {
		// Name the registry explicitly: nothing is allowed plain HTTP by its
		// name alone. This is the registry that was resolved in the user's own
		// project from their --output, reached over the private network, and
		// the builder is a fresh container with no registry credentials.
		args = append(args, "--insecure-registry", host)
	}
	return args
}

func registryHost(ref string) string {
	host, _, _ := strings.Cut(ref, "/")
	return host
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
