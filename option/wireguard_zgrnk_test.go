package option

import (
	"context"
	"testing"

	"github.com/sagernet/sing/common/json"

	"github.com/stretchr/testify/require"
)

func TestWireGuardAmneziaRandomTrailersUnmarshal(t *testing.T) {
	t.Parallel()

	var endpoint WireGuardEndpointOptions
	err := json.UnmarshalContext(context.Background(), []byte(`{
		"address": ["10.0.0.2/32"],
		"private_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"amnezia": {
			"jc": 6,
			"random_trailers": true
		}
	}`), &endpoint)
	require.NoError(t, err)
	require.NotNil(t, endpoint.Amnezia)
	require.True(t, endpoint.Amnezia.RandomTrailers)
}

func TestWireGuardPQOptionsUnmarshal(t *testing.T) {
	t.Parallel()

	var endpoint WireGuardEndpointOptions
	err := json.UnmarshalContext(context.Background(), []byte(`{
		"address": ["10.14.15.2/32"],
		"private_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		"pq": {
			"enabled": true,
			"strict": true,
			"address": "10.14.15.1:4433",
			"server_name": "client.zgrnk.internal",
			"ca": "pem-ca",
			"cert": "pem-cert",
			"key": "pem-key",
			"rotate_interval": "12h",
			"health_interval": "1m"
		}
	}`), &endpoint)
	require.NoError(t, err)
	require.NotNil(t, endpoint.PQ)
	require.True(t, endpoint.PQ.Enabled)
	require.True(t, endpoint.PQ.Strict)
	require.Equal(t, "10.14.15.1:4433", endpoint.PQ.Address)
	require.Equal(t, "client.zgrnk.internal", endpoint.PQ.ServerName)
}
