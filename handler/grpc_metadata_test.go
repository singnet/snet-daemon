package handler

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestBackendMetadata(t *testing.T) {
	caller := metadata.Pairs(
		"Connection", "keep-alive, X-Custom",
		"Keep-Alive", "timeout=5",
		"Proxy-Connection", "keep-alive",
		"Transfer-Encoding", "chunked",
		"Upgrade", "h2c",
		"X-Custom", "first",
		"X-Custom", "second",
		PaymentTypeHeader, "escrow",
	)
	original := caller.Copy()

	require.Equal(t, metadata.MD{
		"x-custom":        {"first", "second"},
		PaymentTypeHeader: {"escrow"},
	}, backendMetadata(caller))
	require.Equal(t, original, caller, "the caller's metadata must not change")
	require.Empty(t, backendMetadata(nil))
}
