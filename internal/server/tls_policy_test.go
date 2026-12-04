package server

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTLSPolicy(t *testing.T) {
	policy, err := ParseTLSPolicy("tls12")
	require.NoError(t, err)
	assert.Equal(t, TLSPolicyTLS12, policy)

	policy, err = ParseTLSPolicy("tls13")
	require.NoError(t, err)
	assert.Equal(t, TLSPolicyTLS13, policy)

	policy, err = ParseTLSPolicy("")
	require.NoError(t, err)
	assert.Equal(t, DefaultTLSPolicy, policy)

	_, err = ParseTLSPolicy("tls11")
	require.ErrorContains(t, err, "unknown TLS policy 'tls11' (must be one of: tls12, tls13)")
}

func TestTLSPolicy_MinVersion(t *testing.T) {
	assert.Equal(t, uint16(tls.VersionTLS12), TLSPolicyTLS12.MinVersion())
	assert.Equal(t, uint16(tls.VersionTLS13), TLSPolicyTLS13.MinVersion())
	assert.Equal(t, uint16(tls.VersionTLS12), TLSPolicy("").MinVersion())
}

func TestTLSPolicy_Permits(t *testing.T) {
	tls12 := &tls.ConnectionState{Version: tls.VersionTLS12}
	tls13 := &tls.ConnectionState{Version: tls.VersionTLS13}

	assert.True(t, TLSPolicyTLS12.Permits(tls12))
	assert.True(t, TLSPolicyTLS12.Permits(tls13))
	assert.False(t, TLSPolicyTLS13.Permits(tls12))
	assert.True(t, TLSPolicyTLS13.Permits(tls13))
}
