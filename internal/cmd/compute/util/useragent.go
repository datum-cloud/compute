package util

import (
	"fmt"
	"runtime"
	"strings"
)

// Version is the plugin's build version. cmd/datumctl-compute sets it from its
// ldflags-stamped version before any command runs.
var Version = "dev"

// UserAgent is the User-Agent every request the plugin makes carries:
// "datumctl-compute/<version> (<os>/<arch>)".
//
// It is set explicitly because client-go's default is derived from the
// executable's file name (datumctl-compute.exe on Windows) and reports
// client-go's version, while the platform attributes a request to the CLI only
// when the first product token is "datumctl" or "datumctl-<plugin>".
func UserAgent() string {
	version := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '+', r == '-':
			return r
		}
		return -1
	}, Version)
	if version == "" {
		version = "dev"
	}
	return fmt.Sprintf("datumctl-compute/%s (%s/%s)", version, runtime.GOOS, runtime.GOARCH)
}
