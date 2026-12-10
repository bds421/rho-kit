package netutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/observability/v2/promutil"
)

// issued is a certificate with its key, to sign others with.
type issued struct {
	cert *x509.Certificate
	der  []byte
	key  *ecdsa.PrivateKey
}

// issue makes a certificate valid from notBefore to notAfter, signed by
// parent or self-signed when parent is nil.
func issue(t *testing.T, name string, isCA bool, notBefore, notAfter time.Time, parent *issued) issued {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  isCA,
		BasicConstraintsValid: true,
	}
	signer, signerKey := template, key
	if parent != nil {
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return issued{cert: cert, der: der, key: key}
}

// staticSource serves fixed material; a nil certificate is an error.
type staticSource struct {
	server, client *tls.Certificate
	cas            *x509.CertPool
}

func (s staticSource) ServerCertificate() (*tls.Certificate, error) {
	if s.server == nil {
		return nil, errors.New("no server certificate")
	}
	return s.server, nil
}

func (s staticSource) ClientCertificate() (*tls.Certificate, error) {
	if s.client == nil {
		return nil, errors.New("no client certificate")
	}
	return s.client, nil
}

func (s staticSource) CAs() (*x509.CertPool, error) {
	if s.cas == nil {
		return nil, errors.New("no CAs")
	}
	return s.cas, nil
}

func pool(certs ...issued) *x509.CertPool {
	p := x509.NewCertPool()
	for _, c := range certs {
		p.AddCert(c.cert)
	}
	return p
}

// expiries gathers the collector's samples by their certificate label.
func expiries(t *testing.T, src CertificateSource) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	_, err := NewCertificateMetricsCollector(src, "internal", WithRegisterer(reg))
	require.NoError(t, err)
	families, err := reg.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, f := range families {
		require.Equal(t, CertificateExpiryMetric, f.GetName())
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			require.Equal(t, "internal", labels["source"])
			got[labels["certificate"]] = m.GetGauge().GetValue()
		}
	}
	return got
}

func TestCertificateMetricsCollector_ReportsLeafAndCA(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	root := issue(t, "root", true, now.Add(-time.Hour), now.Add(365*24*time.Hour), nil)
	intermediate := issue(t, "intermediate", true, now.Add(-time.Hour), now.Add(90*24*time.Hour), &root)
	leaf := issue(t, "service.example.com", false, now.Add(-time.Hour), now.Add(24*time.Hour), &intermediate)
	src := staticSource{
		server: &tls.Certificate{Certificate: [][]byte{leaf.der, intermediate.der}},
		cas:    pool(root),
	}

	got := expiries(t, src)
	assert.Equal(t, map[string]float64{
		"leaf": float64(leaf.cert.NotAfter.Unix()),
		"ca":   float64(root.cert.NotAfter.Unix()),
	}, got)
}

func TestCertificateMetricsCollector_ReportsAnEndedCA(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ca := issue(t, "ca", true, now.Add(-48*time.Hour), now.Add(-time.Hour), nil)
	leaf := issue(t, "service.example.com", false, now.Add(-24*time.Hour), now.Add(24*time.Hour), &ca)

	got := expiries(t, staticSource{server: &tls.Certificate{Certificate: [][]byte{leaf.der}}, cas: pool(ca)})
	assert.InDelta(t, float64(ca.cert.NotAfter.Unix()), got["ca"], 0)
}

func TestCertificateMetricsCollector_ClientOnlySourceAndUntrustedLeaf(t *testing.T) {
	now := time.Now()
	ca := issue(t, "ca", true, now.Add(-time.Hour), now.Add(time.Hour), nil)
	other := issue(t, "other", true, now.Add(-time.Hour), now.Add(time.Hour), nil)
	leaf := issue(t, "client.example.com", false, now.Add(-time.Hour), now.Add(time.Hour), &ca)

	got := expiries(t, staticSource{client: &tls.Certificate{Certificate: [][]byte{leaf.der}}, cas: pool(other)})
	assert.Equal(t, map[string]float64{"leaf": float64(leaf.cert.NotAfter.Unix())}, got)
}

func TestCertificateMetricsCollector_SourceWithoutCertificate(t *testing.T) {
	assert.Empty(t, expiries(t, staticSource{}))
}

func TestCertificateMetricsCollector_FollowsAReload(t *testing.T) {
	cfg, _ := generateRotatableTLSFixture(t)
	src, err := NewFilesCertificateSource(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	before := expiries(t, src)
	require.Contains(t, before, "ca")

	// The fixture ends in an hour; the renewal in two days.
	now := time.Now()
	renewed := issue(t, "renewed", true, now.Add(-time.Hour), now.Add(48*time.Hour), nil)
	keyDER, err := x509.MarshalECPrivateKey(renewed.key)
	require.NoError(t, err)
	writePEMForTest(t, cfg.CACert, "CERTIFICATE", renewed.der)
	writePEMForTest(t, cfg.Cert, "CERTIFICATE", renewed.der)
	writePEMForTest(t, cfg.Key, "EC PRIVATE KEY", keyDER)
	require.NoError(t, src.Reload())
	after := expiries(t, src)
	assert.Greater(t, after["leaf"], before["leaf"])
	assert.Greater(t, after["ca"], before["ca"])
}

func TestNewCertificateMetricsCollector_RejectsMisuseAndReuses(t *testing.T) {
	_, err := NewCertificateMetricsCollector(nil, "internal")
	require.Error(t, err)
	for _, name := range []string{"", "two words", "bad\x00name", strings.Repeat("n", promutil.MaxStaticLabelValueBytes+1)} {
		_, err = NewCertificateMetricsCollector(staticSource{}, name)
		require.ErrorIs(t, err, promutil.ErrInvalidLabelValue, "%q", name)
	}
	_, err = NewCertificateMetricsCollector(staticSource{}, "internal", nil)
	require.Error(t, err)
	assert.Panics(t, func() { WithRegisterer(nil) })

	reg := prometheus.NewRegistry()
	first, err := NewCertificateMetricsCollector(staticSource{}, "internal", WithRegisterer(reg))
	require.NoError(t, err)
	second, err := NewCertificateMetricsCollector(staticSource{}, "internal", WithRegisterer(reg))
	require.NoError(t, err)
	assert.Same(t, first, second)
}

// One source name stands for one source: a second collector of that name
// over another source is refused instead of reporting the first one's
// certificates; another name registers on its own.
func TestNewCertificateMetricsCollector_RefusesANameTakenByAnotherSource(t *testing.T) {
	reg := prometheus.NewRegistry()
	first := staticSource{cas: x509.NewCertPool()}
	_, err := NewCertificateMetricsCollector(first, "internal", WithRegisterer(reg))
	require.NoError(t, err)

	_, err = NewCertificateMetricsCollector(staticSource{cas: x509.NewCertPool()}, "internal", WithRegisterer(reg))
	require.ErrorContains(t, err, "another source")
	_, err = NewCertificateMetricsCollector(uncomparableSource{}, "internal", WithRegisterer(reg))
	require.ErrorContains(t, err, "another source", "a source that cannot be compared is another")

	_, err = NewCertificateMetricsCollector(staticSource{cas: x509.NewCertPool()}, "public", WithRegisterer(reg))
	require.NoError(t, err)
}

// uncomparableSource is a source whose type == would panic on.
type uncomparableSource struct {
	staticSource
	_ []byte
}
