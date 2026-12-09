// SPDX-License-Identifier: AGPL-3.0-only

// Command compute-mcp serves compute's read-only diagnostic tools over MCP,
// alongside the knowledge and skills an assistant reads before calling them:
//
//	POST /mcp                   Streamable HTTP MCP, stateless
//	GET  /llms-full.txt         Knowledge: the compute resource model
//	GET  /runbooks/<name>.md    Skills: triage procedures
//	GET  /healthz               liveness
//
// Served over https when given a certificate (--tls-cert-file, --tls-key-file),
// which is how it is deployed: a caller sends a bearer token to /mcp and the
// assistant will not send one over plain http. Without a certificate it serves
// plain http, for local development.
//
// One process, because compute's capability document names all of those URLs.
// Only /mcp takes a credential; see docs.go for why the documents do not.
//
// The server holds no credential of its own for the project control plane: it
// reads through a client built from the caller's own bearer token. So a tool
// call can never see more than the person who asked, the platform's RBAC stays
// the single enforcement point, and there is no impersonation privilege here to
// escalate with.
//
// The project a request reads is taken from a header, never from a tool
// argument: arguments are chosen by the model, and a model that could name its
// own project would be one prompt-injection away from another tenant's
// workloads. The header is set by the already-authenticated caller.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "golang.org/x/crypto/x509roots/fallback"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/agent"
)

const (
	// projectHeader names the project whose control plane a request reads. Set
	// by the caller, not by the model.
	projectHeader = "X-Datum-Project"

	// serverName and serverVersion identify this server to MCP clients.
	serverName    = "datum-compute-mcp"
	serverVersion = "0.1.0"

	// readHeaderTimeout bounds how long a slow client may hold a connection
	// before sending headers.
	readHeaderTimeout = 10 * time.Second

	// misconfiguredClientNote closes every error a request can fail with before
	// a read is attempted. All of them are the calling client's configuration,
	// and the first assistant to relay the old wording told the user to
	// re-authenticate — so the sentence names the actor and rules that out.
	misconfiguredClientNote = "The person who asked did nothing wrong and re-authenticating will not " +
		"help: this is a configuration problem for whoever operates that client"

	// resourceNamespace is where compute's objects live inside a project's
	// control plane: the project routes to the control plane, and within it
	// everything is in "default". Mirrors util.ResourceNamespace, not imported
	// because that package pulls in the whole datumctl plugin runtime.
	resourceNamespace = "default"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")

	// userAgent is set on every client this server builds. Left unset,
	// client-go derives one from the executable's file name and its own
	// version, so what the control plane records would depend on how the image
	// names the binary.
	userAgent = fmt.Sprintf("compute-mcp/%s (%s/%s)", serverVersion, goruntime.GOOS, goruntime.GOARCH)
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(computev1alpha.AddToScheme(scheme))
}

func main() {
	var (
		addr  string
		files tlsFiles
	)

	flag.StringVar(&addr, "addr", envOr("COMPUTE_MCP_ADDR", ":8080"),
		"address to serve MCP on")
	flag.StringVar(&files.certFile, "tls-cert-file", os.Getenv("COMPUTE_MCP_TLS_CERT_FILE"),
		"serving certificate; set with --tls-key-file to serve https instead of http")
	flag.StringVar(&files.keyFile, "tls-key-file", os.Getenv("COMPUTE_MCP_TLS_KEY_FILE"),
		"key for --tls-cert-file")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if err := files.validate(); err != nil {
		setupLog.Error(err, "refusing to start")
		os.Exit(1)
	}

	// GetConfig resolves the --kubeconfig flag that controller-runtime
	// registers, then KUBECONFIG, then in-cluster config, then ~/.kube/config.
	// Only the endpoint and CA are used; see clientForToken.
	baseConfig, err := ctrl.GetConfig()
	if err != nil {
		setupLog.Error(err, "unable to load control plane configuration")
		os.Exit(1)
	}

	if err := checkControlPlaneEndpoint(baseConfig); err != nil {
		setupLog.Error(err, "refusing to start")
		os.Exit(1)
	}

	if err := run(ctrl.SetupSignalHandler(), addr, files, baseConfig); err != nil {
		setupLog.Error(err, "server failed")
		os.Exit(1)
	}
}

// checkControlPlaneEndpoint refuses to start when the configuration resolved to
// the API server of the cluster this process runs in.
//
// In a pod with no kubeconfig, GetConfig falls back to in-cluster config, and
// clientConfig then hangs a project control-plane path off the local API
// server. Every tool call fails with a 401 that reads like the caller's token
// is bad when the deployment is what is wrong; failing at boot puts the error
// where the mistake is.
//
// The check matches the SHAPE of the mistake, never an address: which control
// plane a deployment reads is deployment configuration, not this repo's.
func checkControlPlaneEndpoint(cfg *rest.Config) error {
	local := localClusterEndpoint()
	if local == "" || !sameEndpoint(cfg.Host, local) {
		return nil
	}
	return fmt.Errorf(
		"control plane endpoint %s is this cluster's own API server: compute-mcp reads Datum "+
			"project control planes, not the cluster it runs in, so the in-cluster fallback is "+
			"never correct. Give the deployment an explicit control plane: mount a kubeconfig "+
			"naming the control plane's address and CA, and point KUBECONFIG at it (or pass "+
			"--kubeconfig)",
		cfg.Host)
}

// localClusterEndpoint returns the API server address in-cluster config
// resolves to, or "" outside a pod. It mirrors rest.InClusterConfig's own
// derivation rather than calling it, so the check still holds when the
// projected ServiceAccount token InClusterConfig also requires is not mounted.
func localClusterEndpoint() string {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return ""
	}
	return "https://" + net.JoinHostPort(host, port)
}

// sameEndpoint compares two API server addresses, ignoring a trailing slash.
func sameEndpoint(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

func run(ctx context.Context, addr string, files tlsFiles, baseConfig *rest.Config) error {
	exec, err := newExecRuntime()
	if err != nil {
		return err
	}
	if exec != nil {
		// Lease creation is atomic across replicas; pruning old claims only
		// affects plans that expired at least a day ago.
		go func() {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for range ticker.C {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if err := exec.nonces.Prune(ctx); err != nil {
					setupLog.Error(err, "pruning exec approval nonces")
				}
				cancel()
			}
		}()
	}
	handler := mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server {
			// A server per request, bound to that caller's identity and
			// project. Nothing is shared between callers.
			s := mcp.NewServer(&mcp.Implementation{
				Name:    serverName,
				Version: serverVersion,
			}, nil)
			deps := depsFromRequestWithExec(r, baseConfig, exec)
			agent.RegisterTools(s, deps)
			if exec != nil {
				agent.RegisterExecTools(s, deps)
			}
			return s
		},
		// Stateless: no session state is needed for read-only tools, and it
		// keeps the server robust against client crashes.
		&mcp.StreamableHTTPOptions{Stateless: true},
	)

	// Served from this same process, so one deployment satisfies every URL
	// compute's capability document points the assistant at.
	docs, err := newKnowledgeHandler()
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	mux.Handle(knowledgePath, docs)
	mux.Handle(runbookPrefix, docs)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}

	setupLog.Info("listening", "scheme", files.scheme(), "addr", addr, "mcp", "/mcp", "docs", docs.paths())
	return serve(ctx, ln, mux, files)
}

// depsFromRequest returns a DepsFor that resolves the caller's identity and
// project from r. Resolution is deferred to call time so a request carrying no
// credentials fails as a tool error the model can report, rather than as a nil
// client panic deep in a handler.
func depsFromRequest(r *http.Request, baseConfig *rest.Config) agent.DepsFor {
	return depsFromRequestWithExec(r, baseConfig, nil)
}

func depsFromRequestWithExec(r *http.Request, baseConfig *rest.Config, exec *execRuntime) agent.DepsFor {
	token := bearerToken(r)
	project := strings.TrimSpace(r.Header.Get(projectHeader))

	return func(context.Context) (agent.ToolDeps, error) {
		if token == "" {
			return agent.ToolDeps{}, fmt.Errorf(
				"no credentials on this request: the client that called this tool did not forward "+
					"the user's identity. %s", misconfiguredClientNote)
		}
		if project == "" {
			return agent.ToolDeps{}, fmt.Errorf(
				"no project on this request: the client that called this tool did not set the %s "+
					"header. %s", projectHeader, misconfiguredClientNote)
		}

		c, err := clientForToken(baseConfig, token, project)
		if err != nil {
			return agent.ToolDeps{}, err
		}
		d := agent.ToolDeps{Reader: agent.NewClientReader(c), Namespace: resourceNamespace}
		if exec != nil {
			d.ExecClient, d.Project, d.BearerToken, d.ExecKey, d.ExecNonces = c, project, token, exec.key, exec.nonces
		}
		return d, nil
	}
}

// projectControlPlanePath returns the API path for a project's control plane. A
// project is addressed by rewriting the host path, not by a namespace named
// after it — the same rewrite internal/quota, internal/referenceddata and
// internal/cmd/compute/util perform.
func projectControlPlanePath(project string) string {
	return fmt.Sprintf("/apis/resourcemanager.miloapis.com/v1alpha1/projects/%s/control-plane", project)
}

// clientConfig derives the REST config one request reads through: the caller's
// token, pointed at their project control plane. The base config supplies the
// endpoint and CA only — every credential field it might carry is cleared
// first, so the server's own identity can never leak into a caller's read.
func clientConfig(baseConfig *rest.Config, token, project string) (*rest.Config, error) {
	// The project arrives in a header and is interpolated into a URL path, so
	// it is validated before it can reshape that path into another API route.
	if errs := validation.IsDNS1123Subdomain(project); len(errs) > 0 {
		return nil, fmt.Errorf("invalid project %q on the %s header sent by the client that called "+
			"this tool: %s. %s", project, projectHeader, strings.Join(errs, "; "), misconfiguredClientNote)
	}

	cfg := rest.AnonymousClientConfig(rest.CopyConfig(baseConfig))
	cfg.BearerToken = token
	cfg.BearerTokenFile = ""
	cfg.UserAgent = userAgent

	host, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, fmt.Errorf("parsing control plane host: %w", err)
	}
	host.Path = projectControlPlanePath(project)
	cfg.Host = host.String()

	return cfg, nil
}

// clientForToken builds a client that reads project's control plane as the
// bearer of token.
func clientForToken(baseConfig *rest.Config, token, project string) (client.Client, error) {
	cfg, err := clientConfig(baseConfig, token, project)
	if err != nil {
		return nil, err
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("building client for caller: %w", err)
	}
	return c, nil
}

// bearerToken extracts a bearer token from the Authorization header.
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(auth[len(prefix):])
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
