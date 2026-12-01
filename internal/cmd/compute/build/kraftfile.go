package build

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// kraftfileNames are the filenames the unikraft CLI recognizes as a
// Kraftfile, in the order it checks them.
var kraftfileNames = []string{
	"kraft.yaml",
	"kraft.yml",
	"Kraftfile.yml",
	"Kraftfile.yaml",
	kraftfileName,
}

const kraftfileName = "Kraftfile"

// runKraftBuild delegates the entire build to unikraft's own CLI
// (https://github.com/unikraft/cli) for --kraftfile, instead of
// reimplementing Kraftfile semantics (rootfs source/format, cmd, ...) here.
//
// unikraft build takes an input directory, not an explicit Kraftfile path —
// it auto-discovers one of kraftfileNames within it — so opts.Kraftfile must
// live directly in that directory under one of those names.
func runKraftBuild(ctx context.Context, opts *Options) error {
	if !slices.Contains(kraftfileNames, filepath.Base(opts.Kraftfile)) {
		return fmt.Errorf(
			"--kraftfile %s has a name the unikraft CLI won't auto-discover; rename it to one of %v",
			displayPath(opts.Kraftfile), kraftfileNames,
		)
	}
	inputDir, err := filepath.Abs(filepath.Dir(opts.Kraftfile))
	if err != nil {
		return fmt.Errorf("resolving Kraftfile directory: %w", err)
	}

	unikraftPath, err := exec.LookPath("unikraft")
	if err != nil {
		where, arg := contextNames(opts.ContextDir)
		return &userError{message: paragraphs(
			"building from a Kraftfile needs the unikraft CLI, which isn't installed.",
			fmt.Sprintf("datumctl compute build creates an image for the MicroVM runtime from the same Dockerfile you'd use for a container. "+
				"Add a Dockerfile to %s, then build it and check it for MicroVM compatibility:\n  datumctl compute build --analyze %s", where, arg),
			"Building from a Kraftfile is deprecated and will be removed in a future release. "+
				"Until then, install the unikraft CLI from https://github.com/unikraft/cli and run this command again.",
		)}
	}

	args := []string{"build", inputDir} //nolint:goconst
	for _, arg := range opts.BuildArgs {
		args = append(args, "--build-arg", arg)
	}
	if opts.Output != "" {
		args = append(args, "--output", opts.Output)
	}

	fmt.Fprintf(os.Stderr, "Building from %s with the unikraft CLI.\n", filepath.Base(opts.Kraftfile))
	fmt.Fprintf(os.Stderr, "Running: %s\n", formatCommand(unikraftPath, args))

	cmd := exec.CommandContext(ctx, unikraftPath, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("unikraft build: %w", err)
	}
	return nil
}

func missingDockerfileError(opts *Options) error {
	if opts.DockerfileExplicit {
		return &userError{message: paragraphs(
			fmt.Sprintf("there's no Dockerfile at %s.", displayPath(opts.Dockerfile)),
			"Check the path you passed to -f.",
		)}
	}
	where, _ := contextNames(opts.ContextDir)
	return &userError{message: paragraphs(
		fmt.Sprintf("there's no Dockerfile in %s.", where),
		"Add a Dockerfile, or use -f to point to one.",
	)}
}

// contextNames returns how a message names the build context dir, and how a
// command passes it.
func contextNames(dir string) (where, arg string) {
	if cwd, err := os.Getwd(); err == nil && cwd == dir {
		return "this folder", "."
	}
	arg = displayPath(dir)
	if !filepath.IsAbs(arg) {
		arg = "./" + arg
	}
	return arg, arg
}

// formatCommand renders path and args as a copy-pasteable shell command,
// quoting only the arguments that actually need it for readability.
func formatCommand(path string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, path)
	for _, arg := range args {
		parts = append(parts, shellQuoteIfNeeded(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuoteIfNeeded(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`*?[]{}()<>|&;~") {
		return s
	}
	return shellQuote(s)
}
