package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// Browsers and reverse proxies add connection-specific headers to HTTP/1.1
// requests. gRPC backends reject them, because HTTP/2 forbids them.
func TestGRPCWebCallWithConnectionHeaders(t *testing.T) {
	for _, test := range []struct {
		name    string
		headers http.Header
	}{
		{"no header", nil},
		{"browser", http.Header{"Connection": {"keep-alive"}}},
		{"nginx", http.Header{"Connection": {"close"}}},
		{"persistent proxy", http.Header{"Connection": {"keep-alive"}, "Keep-Alive": {"timeout=5"}, "Proxy-Connection": {"keep-alive"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend, _, unblock := shutdownBackend(t, "success")
			unblock()
			components := shutdownComponents(t, backend, storage.NewMemStorage())
			seedShutdownChannel(t, components)
			d, err := newDaemon(components)
			require.NoError(t, err)
			d.start()
			t.Cleanup(d.stop)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			payment, _ := metadata.FromOutgoingContext(shutdownPaymentContext(t, ctx, 1))
			request, err := http.NewRequestWithContext(ctx, http.MethodPost,
				"http://"+d.lis.Addr().String()+shutdownMethod, bytes.NewReader(make([]byte, 5)))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/grpc-web+proto")
			request.Header.Set("X-Grpc-Web", "1")
			for key, values := range payment {
				for _, value := range values {
					if strings.HasSuffix(key, "-bin") {
						value = base64.StdEncoding.EncodeToString([]byte(value))
					}
					request.Header.Add(key, value)
				}
			}
			for key, values := range test.headers {
				request.Header[key] = values
			}

			client := &http.Client{Transport: &http.Transport{}}
			t.Cleanup(client.CloseIdleConnections)
			response, err := client.Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			body := new(bytes.Buffer)
			_, err = body.ReadFrom(response.Body)
			require.NoError(t, err)
			require.Empty(t, response.Header.Get("Grpc-Message"))
			require.Contains(t, strings.ToLower(body.String()), "grpc-status: 0")
			assertShutdownChannel(t, components, false, 1)
		})
	}
}
