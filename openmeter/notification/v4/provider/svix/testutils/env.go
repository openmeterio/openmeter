package testutils

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	svix "github.com/svix/svix-webhooks/v2/go"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// The defaults match the Svix service in docker-compose.yaml. Override them
// with SVIX_API_URL, SVIX_JWT_SECRET and SVIX_WEBHOOK_HOST.
//
// The webhook host must reach this machine from inside the Svix container.
// docker-compose.yaml maps host.docker.internal to host-gateway so that it
// also exists on Linux. On Rancher Desktop host-gateway is its VM, not this
// machine, so deliveries fail with connection errors; set
// SVIX_WEBHOOK_HOST=host.rancher-desktop.internal there. Svix also
// refuses private addresses unless SVIX_WHITELIST_SUBNETS allows them, as
// docker-compose.yaml does; a Svix without it fails every delivery with
// "requests to this IP range are blocked".
const (
	DefaultSvixAPIURL      = "http://127.0.0.1:8071"
	DefaultSvixJWTSecret   = "DUMMY_JWT_SECRET"
	DefaultSvixWebhookHost = "host.docker.internal"
)

type TestEnv struct {
	Client *svix.Svix
	Logger *slog.Logger
	Tracer trace.Tracer

	// WebhookHost is advertised by test receivers and must be reachable from Svix.
	WebhookHost string
}

// NewTestEnv configures a client for the live Svix server using the same url,
// signing secret, and organization as test/notification. It creates no resources.
func NewTestEnv(t *testing.T) *TestEnv {
	t.Helper()

	configuredURL := os.Getenv("SVIX_API_URL")
	svixAPIURL := lo.CoalesceOrEmpty(configuredURL, DefaultSvixAPIURL)

	signingSecret := lo.CoalesceOrEmpty(os.Getenv("SVIX_JWT_SECRET"), DefaultSvixJWTSecret)

	webhookHost := lo.CoalesceOrEmpty(os.Getenv("SVIX_WEBHOOK_HOST"), DefaultSvixWebhookHost)

	apiKey, err := NewSvixAuthToken(signingSecret)
	require.NoError(t, err, "generating Svix API token must succeed")

	serverURL, err := url.Parse(svixAPIURL)
	if err != nil || serverURL.Host == "" || (serverURL.Scheme != "http" && serverURL.Scheme != "https") {
		t.Fatal("invalid SVIX_API_URL: expected an absolute HTTP or HTTPS URL")
	}

	client, err := svix.New(apiKey, &svix.SvixOptions{
		ServerUrl: serverURL,
	})
	require.NoError(t, err, "initializing Svix API client must succeed")

	// Only an absent, unconfigured local server is optional. CI and explicitly
	// configured servers must fail loudly if the integration suite cannot run.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for {
		err := client.Health().Get(ctx)
		if err == nil {
			break
		}

		if ctx.Err() != nil {
			t.Fatalf("failed to initialize Svix test environment at %s: check the server and SVIX_API_URL", serverURL.Host)
		}

		if errors.Is(err, syscall.ECONNREFUSED) && configuredURL == "" &&
			os.Getenv("SVIX_JWT_SECRET") == "" && os.Getenv("CI") == "" {
			t.Skipf("WARNING: skipping live Svix tests: no server at %s. Start the Compose Svix service or set SVIX_API_URL and SVIX_JWT_SECRET", serverURL.Host)
		}

		time.Sleep(100 * time.Millisecond)
	}

	logger := slog.New(slog.NewTextHandler(t.Output(), nil))

	tracer := noop.NewTracerProvider().Tracer("svix-provider-test")

	return &TestEnv{
		Client:      client,
		Logger:      logger,
		Tracer:      tracer,
		WebhookHost: webhookHost,
	}
}
