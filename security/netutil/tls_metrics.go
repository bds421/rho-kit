package netutil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// CertificateExpiryMetric is the gauge of [CertificateMetricsCollector].
const CertificateExpiryMetric = "tls_certificate_expiry_timestamp_seconds"

// MetricsOption configures [NewCertificateMetricsCollector].
type MetricsOption func(*metricsConfig)

type metricsConfig struct {
	registerer prometheus.Registerer
}

// WithRegisterer registers the collector with reg instead of
// [prometheus.DefaultRegisterer]. A nil reg panics.
func WithRegisterer(reg prometheus.Registerer) MetricsOption {
	if reg == nil {
		panic("netutil: WithRegisterer requires a non-nil registerer (omit the option for DefaultRegisterer)")
	}
	return func(c *metricsConfig) { c.registerer = reg }
}

// CertificateMetricsCollector reports when the certificate of a
// [CertificateSource] ends (certificate="leaf") and when the trusted CA
// that its chain ends in does (certificate="ca"), in seconds since the
// epoch. It asks the source on every scrape, so a renewal a reloading
// source picked up shows at once. An alert compares it with time():
//
//	tls_certificate_expiry_timestamp_seconds - time() < 14 * 86400
//
// The leaf is the server certificate, or the client certificate for a
// source without one. A leaf whose chain does not verify against the
// source's CAs reports no "ca" sample; its handshakes fail anyway.
type CertificateMetricsCollector struct {
	source CertificateSource
	expiry *prometheus.Desc
}

// NewCertificateMetricsCollector builds the collector over src and
// registers it. name is the static, bounded value of the "source" label
// that tells several sources of one process apart, such as "internal".
// If the registerer already holds an equal collector, that one is
// returned.
func NewCertificateMetricsCollector(src CertificateSource, name string, opts ...MetricsOption) (*CertificateMetricsCollector, error) {
	if src == nil {
		return nil, errors.New("netutil: NewCertificateMetricsCollector requires a non-nil source")
	}
	if name == "" {
		return nil, errors.New("netutil: NewCertificateMetricsCollector requires a non-empty source name")
	}
	cfg := metricsConfig{registerer: prometheus.DefaultRegisterer}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("netutil: NewCertificateMetricsCollector option must not be nil")
		}
		opt(&cfg)
	}
	c := &CertificateMetricsCollector{
		source: src,
		expiry: prometheus.NewDesc(CertificateExpiryMetric,
			"When the certificate ends, in seconds since the epoch: the leaf or the trusted CA its chain ends in.",
			[]string{"certificate"}, prometheus.Labels{"source": name}),
	}
	if err := cfg.registerer.Register(c); err != nil {
		if are, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
			if existing, ok := are.ExistingCollector.(*CertificateMetricsCollector); ok {
				return existing, nil
			}
			return nil, errors.New("netutil: certificate metrics collector already registered with a different type")
		}
		return nil, err
	}
	return c, nil
}

// Describe implements [prometheus.Collector].
func (c *CertificateMetricsCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.expiry }

// Collect implements [prometheus.Collector].
func (c *CertificateMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	own := c.leafChain()
	if own == nil {
		return
	}
	leaf, err := x509.ParseCertificate(own.Certificate[0])
	if err != nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(c.expiry, prometheus.GaugeValue, float64(leaf.NotAfter.Unix()), "leaf")
	roots, err := c.source.CAs()
	if err != nil || roots == nil {
		return
	}
	if ca := trustAnchor(leaf, own.Certificate[1:], roots); ca != nil {
		ch <- prometheus.MustNewConstMetric(c.expiry, prometheus.GaugeValue, float64(ca.NotAfter.Unix()), "ca")
	}
}

// leafChain is the server certificate, or the client certificate when
// the source has no server certificate; nil when it has neither.
func (c *CertificateMetricsCollector) leafChain() *tls.Certificate {
	for _, get := range []func() (*tls.Certificate, error){c.source.ServerCertificate, c.source.ClientCertificate} {
		if own, err := get(); err == nil && own != nil && len(own.Certificate) > 0 {
			return own
		}
	}
	return nil
}

// trustAnchor is the CA in roots that leaf's chain ends in, the one with
// the latest end when several do; nil when the chain does not verify.
// It verifies now and, failing that, at the leaf's start, so a leaf or a
// CA that already ended still reports its end instead of vanishing from
// the alert that should have caught it.
func trustAnchor(leaf *x509.Certificate, rest [][]byte, roots *x509.CertPool) *x509.Certificate {
	intermediates := x509.NewCertPool()
	for _, der := range rest {
		if cert, err := x509.ParseCertificate(der); err == nil {
			intermediates.AddCert(cert)
		}
	}
	opts := x509.VerifyOptions{Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	chains, err := leaf.Verify(opts)
	if err != nil {
		opts.CurrentTime = leaf.NotBefore
		if chains, err = leaf.Verify(opts); err != nil {
			return nil
		}
	}
	var anchor *x509.Certificate
	for _, chain := range chains {
		if ca := chain[len(chain)-1]; anchor == nil || ca.NotAfter.After(anchor.NotAfter) {
			anchor = ca
		}
	}
	return anchor
}
