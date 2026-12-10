package collectors

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/lightninglabs/lndclient"
	"github.com/prometheus/client_golang/prometheus"
)

// PeerCollector is a collector that keeps track of peer information.
type PeerCollector struct {
	peerCountDesc      *prometheus.Desc
	connectedPeersDesc *prometheus.Desc

	pingTimeDesc *prometheus.Desc

	satSentDesc *prometheus.Desc
	satRecvDesc *prometheus.Desc

	bytesSentDesc *prometheus.Desc
	bytesRecvDesc *prometheus.Desc

	lnd lndclient.LightningClient

	// errChan is a channel that we send any errors that we encounter into.
	// This channel should be buffered so that it does not block sends.
	errChan chan<- error
}

// NewPeerCollector returns a new instance of the PeerCollector for the target
// lnd client.
func NewPeerCollector(lnd lndclient.LightningClient,
	errChan chan<- error) *PeerCollector {

	perPeerLabels := []string{"pubkey"}
	return &PeerCollector{
		peerCountDesc: prometheus.NewDesc(
			"lnd_peer_count", "total number of peers",
			nil, nil,
		),
		connectedPeersDesc: prometheus.NewDesc(
			"lnd_peers_connected", "number of currently connected peers",
			nil, nil,
		),
		pingTimeDesc: prometheus.NewDesc(
			"lnd_peer_ping_time_microsecond",
			"ping time for this peer in microseconds",
			perPeerLabels, nil,
		),
		satSentDesc: prometheus.NewDesc(
			"lnd_peer_sent_sat", "satoshis sent to this peer",
			perPeerLabels, nil,
		),
		satRecvDesc: prometheus.NewDesc(
			"lnd_peer_recv_sat", "satoshis received from this peer",
			perPeerLabels, nil,
		),
		bytesSentDesc: prometheus.NewDesc(
			"lnd_peer_sent_byte", "bytes transmitted to this peer",
			perPeerLabels, nil,
		),
		bytesRecvDesc: prometheus.NewDesc(
			"lnd_peer_recv_byte",
			"bytes transmitted from this peer",
			perPeerLabels, nil,
		),
		lnd:     lnd,
		errChan: errChan,
	}
}

// Describe sends the super-set of all possible descriptors of metrics
// collected by this Collector to the provided channel and returns once the
// last descriptor has been sent.
//
// NOTE: Part of the prometheus.Collector interface.
func (p *PeerCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- p.peerCountDesc
	ch <- p.connectedPeersDesc

	ch <- p.pingTimeDesc

	ch <- p.satSentDesc
	ch <- p.satRecvDesc

	ch <- p.bytesSentDesc
	ch <- p.bytesRecvDesc
}

// Collect is called by the Prometheus registry when collecting metrics.
//
// NOTE: Part of the prometheus.Collector interface.
func (p *PeerCollector) Collect(ch chan<- prometheus.Metric) {
	listPeersResp, err := p.lnd.ListPeers(context.Background())
	if err != nil {
		errWithContext := fmt.Errorf("PeerCollector ListPeers failed with: "+
			"%w", err)
		Logger.Error(errWithContext)

		// A deadline exceeded is expected if lnd is temporarily slow
		// to respond (e.g. due to database load). We just skip this
		// scrape cycle and let Prometheus retry on the next interval.
		if !IsDeadlineExceeded(err) {
			p.errChan <- errWithContext
		}

		return
	}

	peerCount := float64(len(listPeersResp))
	ch <- prometheus.MustNewConstMetric(
		p.peerCountDesc, prometheus.CounterValue, peerCount,
	)
	ch <- prometheus.MustNewConstMetric(
		p.connectedPeersDesc, prometheus.GaugeValue, peerCount,
	)

	for _, peer := range listPeersResp {
		pubkeyStr := hex.EncodeToString(peer.Pubkey[:])

		ch <- prometheus.MustNewConstMetric(
			p.pingTimeDesc, prometheus.CounterValue,
			float64(peer.PingTime), pubkeyStr,
		)
		ch <- prometheus.MustNewConstMetric(
			p.satSentDesc, prometheus.GaugeValue,
			float64(peer.Sent), pubkeyStr,
		)
		ch <- prometheus.MustNewConstMetric(
			p.satRecvDesc, prometheus.GaugeValue,
			float64(peer.Received), pubkeyStr,
		)
		ch <- prometheus.MustNewConstMetric(
			p.bytesSentDesc, prometheus.GaugeValue,
			float64(peer.BytesSent), pubkeyStr,
		)
		ch <- prometheus.MustNewConstMetric(
			p.bytesRecvDesc, prometheus.GaugeValue,
			float64(peer.BytesReceived), pubkeyStr,
		)
	}
}
