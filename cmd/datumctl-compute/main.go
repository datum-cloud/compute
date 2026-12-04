package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/go-logr/logr"
	"go.datum.net/datumctl/plugin"
	"go.miloapis.com/service-catalog/pkg/activation"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/compute/internal/cmd/compute"
	"go.datum.net/compute/internal/cmd/compute/build"
	"go.datum.net/compute/internal/cmd/compute/util"
)

// version is set at build time via ldflags.
var version = "dev"

func main() {
	ctrllog.SetLogger(logr.Discard())
	build.PluginVersion = version

	plugin.ServeManifest(plugin.Manifest{
		Name:          "compute",
		Version:       version,
		Description:   "Deploy and manage containerized workloads on Datum Cloud",
		APIVersion:    1,
		MinAPIVersion: 1,
	})

	err := compute.Command().Execute()
	if err == nil {
		return
	}

	var exitErr *util.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.Err != nil {
			fmt.Fprintln(os.Stderr, "Error:", exitErr.Err)
		}
		os.Exit(exitErr.Code)
	}

	// The activation SDK already wrote its user-facing copy to stderr; only
	// non-SDK errors need printing here (cobra's own printing is silenced).
	var activationErr *activation.Error
	if !errors.As(err, &activationErr) {
		fmt.Fprintln(os.Stderr, "Error:", err)
	}

	// Plugins are exec'd binaries, so the plugin owns its exit status. Map the
	// SDK's typed errors onto the documented exit-code contract (10–13); any
	// other error exits 1.
	os.Exit(activation.ExitCodeOf(err))
}
