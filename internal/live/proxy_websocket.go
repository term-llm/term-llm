package live

import (
	"context"
	"net/http"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func dialAttributedWebSocket(dialer *websocket.Dialer, ctx context.Context, endpoint string, header http.Header) (*websocket.Conn, *http.Response, error) {
	return dialer.DialContext(ctx, endpoint, proxyclient.Annotate(endpoint, header))
}

// Check the actual operation as well as any earlier root lookup. A proxy
// binding may cover a specific HTTP operation underneath the configured base.
func scopedLiveHTTPClient(client *http.Client, base, endpoint string, headers map[string]string) *http.Client {
	if _, delegated := proxyclient.Lookup(endpoint); delegated {
		return client
	}
	return providerhttp.WithHeaders(client, base, false, headers)
}
