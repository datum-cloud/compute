// SPDX-License-Identifier: AGPL-3.0-only

package build

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// plainHTTPRegistry serves an in-memory registry over plain HTTP and routes
// every registry call to it, whatever host the reference names, so a name
// like reg.datum.test:5000 behaves like a real in-network registry. Without
// this, ggcr treats 127.0.0.1 as insecure on its own and the HTTPS failure
// couldn't be reproduced.
func plainHTTPRegistry(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	registryTransport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	t.Cleanup(func() { registryTransport = nil })
}

const (
	plainRegistryRef    = "reg.datum.test:5000/official/hello:v1"
	privateRegistryHost = "reg-default-us-central-1-0.instances.datum.internal:5000"
	privateRegistryRef  = privateRegistryHost + "/official/hello:v1"
)

func TestPushToPlainHTTPRegistry(t *testing.T) {
	plainHTTPRegistry(t)
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("fails without the flag and names it", func(t *testing.T) {
		_, err := pushImage(context.Background(), &Options{Ref: plainRegistryRef}, img)
		if err == nil {
			t.Fatal("expected the HTTPS push to a plain-HTTP registry to fail")
		}
		var ue *userError
		if !errors.As(err, &ue) {
			t.Fatalf("want a userError, got %T: %v", err, err)
		}
		for _, want := range []string{"reg.datum.test:5000", "--insecure-registry reg.datum.test:5000"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	})

	tests := []struct {
		name     string
		ref      string
		insecure []string
	}{
		{name: "host:port flag", ref: plainRegistryRef, insecure: []string{"reg.datum.test:5000"}},
		{name: "host-only flag", ref: plainRegistryRef, insecure: []string{"reg.datum.test"}},
		{name: "private network name with the flag", ref: privateRegistryRef, insecure: []string{privateRegistryHost}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			digestRef, err := pushImage(context.Background(), &Options{Ref: tt.ref, InsecureRegistries: tt.insecure}, img)
			if err != nil {
				t.Fatalf("push failed: %v", err)
			}
			if !strings.Contains(digestRef, "@sha256:") {
				t.Errorf("pushed ref %q is not pinned by digest", digestRef)
			}

			ref, err := parseRegistryRef(tt.ref, tt.insecure)
			if err != nil {
				t.Fatal(err)
			}
			desc, err := remote.Get(ref, registryOptions(context.Background())...)
			if err != nil {
				t.Fatal(err)
			}
			if desc.MediaType != types.OCIImageIndex {
				t.Fatalf("tag resolves to %s, want an OCI index", desc.MediaType)
			}
			idx, err := desc.ImageIndex()
			if err != nil {
				t.Fatal(err)
			}
			m, err := idx.IndexManifest()
			if err != nil {
				t.Fatal(err)
			}
			if len(m.Manifests) != 1 || m.Manifests[0].Platform == nil ||
				m.Manifests[0].Platform.OS != computePlatformOS || m.Manifests[0].Platform.Architecture != computePlatformArch {
				t.Fatalf("index manifests = %+v, want one %s/%s entry", m.Manifests, computePlatformOS, computePlatformArch)
			}
		})
	}
}

// A .datum.internal name is not trusted by its suffix: an HTTP-only registry
// there is refused until the user names it, and the error names the flag.
func TestInternalHTTPOnlyRegistryNeedsTheFlag(t *testing.T) {
	plainHTTPRegistry(t)
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pushImage(context.Background(), &Options{Ref: privateRegistryRef}, img)
	if err == nil {
		t.Fatal("push to an HTTP-only .datum.internal registry succeeded without --insecure-registry")
	}
	var ue *userError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), "--insecure-registry "+privateRegistryHost) {
		t.Fatalf("want a userError naming the flag, got %T: %v", err, err)
	}
	if _, err := ImagePlatforms(context.Background(), privateRegistryRef); err == nil {
		t.Error("ImagePlatforms read an HTTP-only .datum.internal registry without the flag")
	}
	if allowsInsecure(privateRegistryHost, nil) {
		t.Error("allowsInsecure trusts a .datum.internal name with no flag")
	}
}

func TestPublicHostIsNeverDowngraded(t *testing.T) {
	for _, registry := range []string{"ghcr.io", "registry.datumproxy.net", "evildatum.internal", "reg.datum.internal.example.com:5000", privateRegistryHost} {
		if allowsInsecure(registry, nil) {
			t.Errorf("allowsInsecure(%q) = true without a flag", registry)
		}
	}
	if allowsInsecure("ghcr.io", []string{"reg.datum.test"}) {
		t.Error("a flag for one registry must not allow another")
	}
}

func TestValidateInsecureRegistries(t *testing.T) {
	if err := validateInsecureRegistries([]string{"reg.test:5000", "reg.test"}); err != nil {
		t.Errorf("valid hosts rejected: %v", err)
	}
	for _, bad := range []string{"", "http://reg.test:5000", "reg.test/official", "reg test"} {
		err := validateInsecureRegistries([]string{bad})
		if err == nil || !strings.Contains(err.Error(), "--insecure-registry") {
			t.Errorf("validateInsecureRegistries(%q) = %v, want a flag-naming error", bad, err)
		}
	}
}

func TestOfficialRepoWarning(t *testing.T) {
	const host = "reg.instances.datum.internal:5000"
	tests := []struct {
		image string
		want  []string // empty means no warning
	}{
		{image: host + "/hello:v1", want: []string{"official/hello", "Use " + host + "/official/hello:v1 instead."}},
		{image: host + "/hello", want: []string{"Use " + host + "/official/hello:latest instead."}},
		{image: host + "/official/hello:v1"},
		{image: host + "/official/team/hello:v1"},
		{image: "ghcr.io/acme/api:1"},
		{image: "hello:v1"}, // Docker Hub: library/hello
	}
	for _, tt := range tests {
		got := OfficialRepoWarning(tt.image)
		if len(tt.want) == 0 {
			if got != "" {
				t.Errorf("OfficialRepoWarning(%q) = %q, want none", tt.image, got)
			}
			continue
		}
		for _, want := range tt.want {
			if !strings.Contains(got, want) {
				t.Errorf("OfficialRepoWarning(%q) = %q, missing %q", tt.image, got, want)
			}
		}
	}
}
