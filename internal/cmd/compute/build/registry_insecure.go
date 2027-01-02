// SPDX-License-Identifier: AGPL-3.0-only

package build

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// registryTransport replaces the default HTTP transport for registry calls
// when set. Tests use it to reach a local server under a non-local name.
var registryTransport http.RoundTripper

// registryOptions are the remote options every registry call shares.
func registryOptions(ctx context.Context) []remote.Option {
	opts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(registryKeychain),
	}
	if registryTransport != nil {
		opts = append(opts, remote.WithTransport(registryTransport))
	}
	return opts
}

// parseRegistryRef parses image, allowing plain HTTP to its registry only when
// the registry is named in insecure. Pushes are HTTPS-only otherwise, whatever
// the host's name looks like, because the client sends credentials from its
// registry keychain. An allowed registry is still tried over HTTPS first; HTTP
// is the fallback.
func parseRegistryRef(image string, insecure []string) (name.Reference, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return nil, err
	}
	if !allowsInsecure(ref.Context().RegistryStr(), insecure) {
		return ref, nil
	}
	return name.ParseReference(image, name.Insecure)
}

func allowsInsecure(registry string, insecure []string) bool {
	registry = strings.ToLower(registry)
	host := registry
	if h, _, err := net.SplitHostPort(registry); err == nil {
		host = h
	}
	for _, entry := range insecure {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == registry || entry == host {
			return true
		}
	}
	return false
}

// validateInsecureRegistries rejects entries that aren't a bare host[:port],
// so a typo can't quietly leave a registry on HTTPS.
func validateInsecureRegistries(insecure []string) error {
	for _, entry := range insecure {
		if entry == "" || strings.Contains(entry, "://") || strings.Contains(entry, "/") || strings.ContainsAny(entry, " \t") {
			return &userError{message: paragraphs(
				fmt.Sprintf("--insecure-registry %q isn't a registry host.", entry),
				"Give the registry's host name and optional port, like registry.example.internal:5000, with no http:// and no path.",
			)}
		}
	}
	return nil
}

// httpToHTTPSError is the error text net/http gives when it speaks TLS to a
// plain-HTTP server; it has no exported type to match on.
const httpToHTTPSError = "server gave HTTP response to HTTPS client"

// insecureRegistryError rewords a TLS-to-plain-HTTP failure into a user error
// that names the flag. Other errors return nil.
func insecureRegistryError(ref name.Reference, err error) error {
	if err == nil || !strings.Contains(err.Error(), httpToHTTPSError) {
		return nil
	}
	registry := ref.Context().RegistryStr()
	return &userError{
		message: paragraphs(
			fmt.Sprintf("%s only speaks plain HTTP, but datumctl connects with HTTPS first.", registry),
			fmt.Sprintf("If %s is a registry you trust, for example one on your project's private network, add\n--insecure-registry %s to allow plain HTTP to it.", registry, registry),
		),
		cause: err,
	}
}

// OfficialRepoWarning returns a warning when image is on a registry with a
// repository that has no folder in front of its name, like <host>/hello:v1,
// or "" when there is nothing to warn about. The Compute runtime pulls images
// anonymously and resolves such a repository as official/<name> on that
// registry, so <host>/official/hello:v1 is the reference that pulls. Only the
// no-folder shape is flagged: that is the case observed to fail, and
// reference shapes like ghcr.io/acme/api are left alone. Docker Hub references
// are never flagged, since Docker Hub names always carry a folder.
func OfficialRepoWarning(image string) string {
	ref, err := name.ParseReference(image)
	if err != nil {
		return ""
	}
	repo := ref.Context().RepositoryStr()
	if strings.Contains(repo, "/") {
		return ""
	}
	registry := ref.Context().RegistryStr()
	suggestion := strings.Replace(ref.Name(), registry+"/", registry+"/official/", 1)
	return fmt.Sprintf("warning: the Compute runtime pulls images anonymously and looks up %s as official/%s on %s, so this image may not be found when it's deployed.\n"+
		"Use %s instead.", image, repo, registry, suggestion)
}

const insecureRegistryUsage = "Allow plain HTTP to this registry (HOST[:PORT], repeatable); pushes are HTTPS-only without it"
