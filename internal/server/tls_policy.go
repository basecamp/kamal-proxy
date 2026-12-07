package server

import (
	"crypto/tls"
	"fmt"
	"strings"
)

type TLSPolicy string

const (
	TLSPolicyTLS12 TLSPolicy = "tls12"
	TLSPolicyTLS13 TLSPolicy = "tls13"

	DefaultTLSPolicy = TLSPolicyTLS12
)

var tlsPolicies = []TLSPolicy{TLSPolicyTLS12, TLSPolicyTLS13}

func ParseTLSPolicy(value string) (TLSPolicy, error) {
	if value == "" {
		return DefaultTLSPolicy, nil
	}

	for _, policy := range tlsPolicies {
		if value == string(policy) {
			return policy, nil
		}
	}

	return "", fmt.Errorf("unknown TLS policy '%s' (must be one of: %s)", value, tlsPolicyNames())
}

func (p TLSPolicy) MinVersion() uint16 {
	if p == TLSPolicyTLS13 {
		return tls.VersionTLS13
	}
	return tls.VersionTLS12
}

func (p TLSPolicy) Permits(state *tls.ConnectionState) bool {
	return state.Version >= p.MinVersion()
}

func tlsPolicyNames() string {
	names := make([]string, len(tlsPolicies))
	for i, policy := range tlsPolicies {
		names[i] = string(policy)
	}
	return strings.Join(names, ", ")
}
