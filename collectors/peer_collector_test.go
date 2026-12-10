package collectors

import (
	"context"
	"testing"

	"github.com/lightninglabs/lndclient"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type listPeersClient struct {
	lndclient.LightningClient

	peers []lndclient.Peer
}

func (l *listPeersClient) ListPeers(context.Context) ([]lndclient.Peer, error) {
	return l.peers, nil
}

func TestConnectedPeers(t *testing.T) {
	client := &listPeersClient{}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(NewPeerCollector(client, nil))

	peers := make([]lndclient.Peer, 2)
	peers[1].Pubkey[0] = 1
	for _, count := range []int{2, 1, 0} {
		client.peers = peers[:count]
		families, err := registry.Gather()
		require.NoError(t, err)

		var foundGauge, foundCounter bool
		for _, family := range families {
			switch family.GetName() {
			case "lnd_peers_connected":
				gauge := family.GetMetric()[0].GetGauge()
				require.NotNil(t, gauge)
				require.Equal(t, float64(count), gauge.GetValue())
				foundGauge = true

			case "lnd_peer_count":
				counter := family.GetMetric()[0].GetCounter()
				require.NotNil(t, counter)
				require.Equal(t, float64(count), counter.GetValue())
				foundCounter = true
			}
		}
		require.True(t, foundGauge, "missing connected peers gauge")
		require.True(t, foundCounter, "missing legacy peer counter")
	}
}
