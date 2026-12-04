// SPDX-License-Identifier: AGPL-3.0-only

package build

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.datum.net/compute/internal/cmd/compute/build/remote"
	"go.datum.net/compute/internal/cmd/compute/logs"
	"go.datum.net/compute/internal/cmd/compute/util"
)

// PluginVersion is this plugin's release version, set by main from the
// version the release build stamps in. A remote build downloads the same
// release into the builder, so the builder runs the code the user is running.
// It is "dev" for a plugin that wasn't built by the release process.
var PluginVersion = "dev"

// pluginArchive is the release asset of the linux/amd64 plugin, the platform
// the builder runs on.
const pluginArchive = "datumctl-compute_Linux_x86_64.tar.gz"

// pluginDownloadURL is where the builder downloads version of the plugin
// from, or "" when version isn't a release.
func pluginDownloadURL(version string) string {
	if !strings.HasPrefix(version, "v") || strings.ContainsAny(version, "/ \t\n?#") {
		return ""
	}
	return "https://github.com/datum-cloud/compute/releases/download/" + version + "/" + pluginArchive
}

// runRemote implements "build --remote": the build runs on a throwaway
// builder workload in the user's project and pushes to a registry there.
func runRemote(cmd *cobra.Command, opts *Options) error {
	if opts.ContextDir == "" {
		opts.ContextDir = "."
	}
	contextDir, err := filepath.Abs(opts.ContextDir)
	if err != nil {
		return fmt.Errorf("resolving build context: %w", err)
	}
	opts.ContextDir = contextDir

	output := parseOutput(opts.Output)
	if err := validateRemoteOptions(opts, output); err != nil {
		return err
	}
	if err := validateOutputOptions(opts, output); err != nil {
		return err
	}
	if warning := OfficialRepoWarning(output.value); warning != "" {
		fmt.Fprintln(os.Stderr, warning+"\n")
	}

	dockerfile, err := resolveDockerfilePath(opts.ContextDir, opts.Dockerfile, opts.DockerfileExplicit)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dockerfile); os.IsNotExist(err) {
		return missingDockerfileError(opts)
	}
	relDockerfile, err := filepath.Rel(opts.ContextDir, dockerfile)
	if err != nil || relDockerfile == ".." || strings.HasPrefix(relDockerfile, ".."+string(filepath.Separator)) {
		return &userError{message: paragraphs(
			fmt.Sprintf("The Dockerfile %s is outside the build context %s.", displayPath(dockerfile), displayPath(opts.ContextDir)),
			"A remote build only sends the build context to the builder. Move the Dockerfile into the context, or make the context a folder that contains it.",
		)}
	}

	image := opts.RemoteBuilderImage
	pluginURL := pluginDownloadURL(PluginVersion)
	if image == "" {
		image = remote.DefaultBuilderImage
		if pluginURL == "" {
			return &userError{message: paragraphs(
				fmt.Sprintf("This datumctl compute plugin is a development build (%s), so there's no release to download into the builder.", PluginVersion),
				"Pass --remote-builder-image with an image that has buildkitd and datumctl-compute on its PATH, or use a released plugin.",
			)}
		}
	}

	buildArgs := resolveRemoteBuildArgs(opts.BuildArgs)

	project := util.ProjectFromCmd(cmd)
	kube, err := util.NewClient(project)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()

	target, err := remote.ResolveTarget(ctx, kube, output.value, opts.RemoteRegistry)
	if err != nil {
		return remoteError(err)
	}

	if !opts.Push {
		ok, err := confirmRegistryPush(output.value)
		if err != nil {
			return err
		}
		if !ok {
			return &userError{message: "push cancelled, so nothing was built."}
		}
	}

	runner := &remote.Runner{
		Kube:   kube,
		Status: os.Stderr,
		Follow: func(ctx context.Context, workload string, since time.Time, emit func(string)) error {
			return logs.FollowLines(ctx, project, workload, since, os.Stderr, emit)
		},
	}
	ref, err := runner.Run(ctx, remote.Options{
		ContextDir:  opts.ContextDir,
		Dockerfile:  filepath.ToSlash(relDockerfile),
		BuildArgs:   buildArgs,
		Stage:       opts.BuildTarget,
		Analyze:     opts.Analyze,
		Target:      target,
		Location:    opts.RemoteLocation,
		Image:       image,
		PluginURL:   pluginURL,
		Timeout:     opts.Timeout,
		KeepBuilder: opts.KeepBuilder,
		Verbose:     opts.Verbose,
	})
	if err != nil {
		return remoteError(err)
	}

	fmt.Fprintf(os.Stderr, "\nPushed %s\n", ref)
	fmt.Fprintf(os.Stderr, "Deploy it with:\n  datumctl compute deploy <name> --image %s --runtime-class microvm --http-port 8080\n", ref)
	fmt.Println(ref)
	return nil
}

func validateRemoteOptions(opts *Options, output outputSpec) error {
	switch {
	case opts.Kraftfile != "":
		return &userError{message: "--remote can't be used with --kraftfile; a Kraftfile build needs the unikraft CLI on your machine."}
	case opts.Fix:
		return &userError{message: paragraphs(
			"--remote can't be used with --fix, because --fix edits your Dockerfile and the build runs somewhere else.",
			"Run datumctl compute build --fix . locally first, or use --analyze to see what it would change.",
		)}
	case opts.BuildkitHost != "":
		return &userError{message: "--remote builds on its own BuildKit, so it can't be combined with --buildkit-host."}
	case output.kind != outputRegistry:
		return &userError{message: paragraphs(
			"--remote pushes the image to a registry in your project, so it needs --output with a registry image.",
			"Deploy a registry first (datumctl compute deploy registry --image docker.io/library/registry:2 --runtime-class general-purpose --http-port 5000), then add --output <its URL>/official/"+imageNameFor(opts.ContextDir)+":latest.",
		)}
	}
	return nil
}

// resolveRemoteBuildArgs fills in KEY-only build args from the environment,
// as a local build does, since the builder can't see this machine's
// environment. Values travel in the builder's workload spec, so they're
// visible to anyone who can read workloads in the project; the help says so.
func resolveRemoteBuildArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if strings.Contains(a, "=") {
			out = append(out, a)
			continue
		}
		if v, ok := os.LookupEnv(a); ok {
			out = append(out, a+"="+v)
		}
	}
	return out
}

// remoteError words a failure from the remote package for the user.
func remoteError(err error) error {
	if err == nil {
		return nil
	}
	return &userError{message: err.Error(), cause: err}
}
