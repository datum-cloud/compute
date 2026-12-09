// SPDX-License-Identifier: AGPL-3.0-only

package remote

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	urlinfo "go.datum.net/compute/internal/cmd/compute/url"
	"go.datum.net/compute/internal/cmd/compute/util"
)

// privateNetworkSuffix is the DNS zone instances publish private names in.
const privateNetworkSuffix = ".datum.internal"

// Target is where a remote build pushes, and what it calls the result.
type Target struct {
	// PushRef is the image reference the builder pushes to: a name on the
	// project's private network, since the builder can't reach the public
	// *.datumproxy.net edge.
	PushRef string
	// PublicRepo is the repository (without tag or digest) the result is
	// reported under, which is the one the user asked for and the Compute
	// runtime pulls from.
	PublicRepo string
	// Network and Location are where the registry runs; the builder runs there
	// too, so it can reach the registry by its private name. Empty when the
	// registry wasn't discovered.
	Network  string
	Location string
	// Workload is the registry's workload, for messages. Empty when the push
	// address was given explicitly.
	Workload string
}

// ResolveTarget works out where the builder pushes output.
//
// When privateRegistry (HOST[:PORT]) is set, that's the address. Otherwise,
// when output's host is a URL of a workload in this project, such as the
// *.datumproxy.net name "datumctl compute deploy" printed for a registry:2
// workload, the registry's private address is read from the workload's
// instance. A host already in the private network is used as it is.
func ResolveTarget(ctx context.Context, c client.Client, output, privateRegistry string) (Target, error) {
	ref, err := name.ParseReference(output)
	if err != nil {
		return Target{}, fmt.Errorf("--output %q isn't an image reference: %w", output, err)
	}
	if _, isDigest := ref.(name.Digest); isDigest {
		return Target{}, fmt.Errorf("--output %q names a digest; give a tag, such as %s:latest", output, ref.Context().Name())
	}
	tag := ref.Identifier()
	repo := ref.Context().RepositoryStr()
	publicHost := ref.Context().RegistryStr()
	t := Target{PublicRepo: ref.Context().Name()}

	if privateRegistry != "" {
		t.PushRef = fmt.Sprintf("%s/%s:%s", privateRegistry, repo, tag)
		return t, nil
	}

	host := hostOnly(publicHost)
	if strings.HasSuffix(host, privateNetworkSuffix) {
		t.PushRef = output
		return t, nil
	}

	found, err := discover(ctx, c, host)
	if err != nil {
		return Target{}, err
	}
	if found == nil {
		return Target{}, &NotInProjectError{Host: publicHost}
	}
	t.PushRef = fmt.Sprintf("%s:%d/%s:%s", found.Host, found.Port, repo, tag)
	t.Network, t.Location, t.Workload = found.Network, found.Location, found.Workload
	return t, nil
}

// NotInProjectError is returned when --output's registry isn't a workload of
// this project, so there's no private address to push to.
type NotInProjectError struct{ Host string }

func (e *NotInProjectError) Error() string {
	return fmt.Sprintf("%s isn't a workload URL in this project, so the builder has no private address to push to.\n\n"+
		"A remote build pushes over your project's private network, because the builder can't reach the public edge. "+
		"Deploy a registry in this project first (datumctl compute deploy registry --image docker.io/library/registry:2 --runtime-class general-purpose --http-port 5000), "+
		"and use its URL in --output. If the registry has a private name already, pass it with --remote-registry HOST[:PORT].", e.Host)
}

type privateAddress struct {
	Host     string
	Port     int32
	Network  string
	Location string
	Workload string
}

// discover finds the workload serving publicHost and one of its instances'
// private names. It returns nil when no workload serves that host.
func discover(ctx context.Context, c client.Client, publicHost string) (*privateAddress, error) {
	infos, err := urlinfo.ForAll(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("looking up the workload for %s: %w", publicHost, err)
	}
	var match *urlinfo.Info
	names := make([]string, 0, len(infos))
	for n := range infos {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for _, h := range infos[n].Hostnames {
			if u, err := url.Parse(h.URL); err == nil && strings.EqualFold(u.Hostname(), publicHost) {
				match = infos[n]
			}
		}
		if match != nil {
			break
		}
	}
	if match == nil {
		return nil, nil
	}
	if match.Port == 0 {
		return nil, fmt.Errorf("workload %q has no HTTP port, so there's nothing to push to", match.WorkloadName)
	}

	var instances computev1alpha.InstanceList
	if err := c.List(ctx, &instances, client.InNamespace(util.ResourceNamespace),
		client.MatchingLabels{computev1alpha.WorkloadNameLabel: match.WorkloadName}); err != nil {
		return nil, fmt.Errorf("listing the instances of %q: %w", match.WorkloadName, err)
	}
	sort.Slice(instances.Items, func(i, j int) bool { return instances.Items[i].Name < instances.Items[j].Name })
	for i := range instances.Items {
		inst := &instances.Items[i]
		for _, dns := range inst.Status.DNS {
			for _, h := range dns.Hostnames {
				if !strings.HasSuffix(h, privateNetworkSuffix) {
					continue
				}
				loc := ""
				if inst.Spec.Location != nil {
					loc = inst.Spec.Location.Name
				}
				return &privateAddress{
					Host: h, Port: match.Port, Network: dns.Network.Name,
					Location: loc, Workload: match.WorkloadName,
				}, nil
			}
		}
	}
	return nil, fmt.Errorf("workload %q has no instance with a published private name yet. Wait for it to finish rolling out (datumctl compute watch %s) and try again", match.WorkloadName, match.WorkloadName)
}

// hostOnly drops the port from a registry's host[:port].
func hostOnly(registry string) string {
	registry = strings.ToLower(registry)
	if h, _, err := net.SplitHostPort(registry); err == nil {
		return h
	}
	return registry
}
