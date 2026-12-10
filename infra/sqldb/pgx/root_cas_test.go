package pgx

import (
	"crypto/tls"
	"crypto/x509"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/core/v2/tlsclone"
)

func TestApplyRootCAs_EachHandshakeAsksForTheRoots(t *testing.T) {
	pcfg := parseForTest(t, "host=db1.example.com,db2.example.com user=u dbname=db sslmode=verify-full")
	asked := 0
	require.NoError(t, applyRootCAs(pcfg, func() (*x509.CertPool, error) { asked++; return x509.NewCertPool(), nil }))

	// pgxpool dials with a copy of ConnConfig per connection.
	conn := pcfg.ConnConfig.Copy()
	for i, tc := range []*tls.Config{conn.TLSConfig, conn.Fallbacks[0].TLSConfig} {
		assert.True(t, tlsclone.VerifiesPeer(tc), "the kit's verifier replaces stdlib verification")
		assert.NotEmpty(t, tc.ServerName)
		err := tc.VerifyConnection(tls.ConnectionState{ServerName: tc.ServerName})
		require.Error(t, err, "a server without a certificate")
		assert.Equal(t, i+1, asked)
	}
}

func TestApplyRootCAs_RequiresVerifyFull(t *testing.T) {
	roots := func() (*x509.CertPool, error) { return x509.NewCertPool(), nil }
	for _, mode := range []string{"verify-ca", "require"} {
		pcfg := parseForTest(t, "host=db.example.com user=u dbname=db sslmode="+mode)
		require.ErrorContains(t, applyRootCAs(pcfg, roots), "requires sslmode=verify-full", mode)
	}
	pcfg := parseForTest(t, "host=db.example.com user=u dbname=db sslmode=verify-full")
	require.NoError(t, applyRootCAs(pcfg, nil))
	assert.Nil(t, pcfg.ConnConfig.TLSConfig.VerifyConnection)
}
