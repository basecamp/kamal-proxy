package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/basecamp/kamal-proxy/internal/server"
)

func TestDeployCommand_TLSRequiresHost(t *testing.T) {
	assertTLSHostValidation := func(t *testing.T, hosts []string, allowed bool) {
		t.Helper()

		cmd := newDeployCommand()
		cmd.args.ServiceOptions.Hosts = hosts
		cmd.args.ServiceOptions.TLSEnabled = true

		err := cmd.preRun(cmd.cmd, []string{"test-service"})

		if allowed {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "host must be set when using TLS")
			require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
		}
	}

	assertTLSHostValidation(t, nil, false)
	assertTLSHostValidation(t, []string{""}, false)
	assertTLSHostValidation(t, []string{"*.example.com", ""}, false)

	assertTLSHostValidation(t, []string{"example.com"}, true)
	assertTLSHostValidation(t, []string{"example.com", "*.example.com"}, true)
}

func TestDeployCommand_TLSOnDemandURL(t *testing.T) {
	t.Run("host is not required when a TLS on-demand URL is set", func(t *testing.T) {
		cmd := newDeployCommand()
		cmd.args.ServiceOptions.TLSEnabled = true
		cmd.args.ServiceOptions.TLSOnDemandURL = "https://example.com/allow-host"

		require.NoError(t, cmd.preRun(cmd.cmd, []string{"test-service"}))
	})

	t.Run("hosts cannot be combined with a TLS on-demand URL", func(t *testing.T) {
		cmd := newDeployCommand()
		cmd.args.ServiceOptions.TLSEnabled = true
		cmd.args.ServiceOptions.TLSOnDemandURL = "https://example.com/allow-host"
		cmd.args.ServiceOptions.Hosts = []string{"example.com"}

		err := cmd.preRun(cmd.cmd, []string{"test-service"})
		require.ErrorContains(t, err, "cannot set hosts when using a TLS on-demand URL")
		require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
	})

	t.Run("the TLS on-demand URL must be valid", func(t *testing.T) {
		cmd := newDeployCommand()
		cmd.args.ServiceOptions.TLSEnabled = true
		cmd.args.ServiceOptions.TLSOnDemandURL = "ftp://example.com/allow-host"

		err := cmd.preRun(cmd.cmd, []string{"test-service"})
		require.ErrorContains(t, err, "unsupported scheme")
		require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
	})
}

func TestDeployCommand_CanonicalHostValidation(t *testing.T) {
	tests := []struct {
		name          string
		hosts         []string
		canonicalHost string
		expectError   bool
		expectedError string
	}{
		{
			name:          "valid canonical host in hosts list",
			hosts:         []string{"example.com", "www.example.com"},
			canonicalHost: "example.com",
			expectError:   false,
		},
		{
			name:          "valid canonical host in hosts list with www",
			hosts:         []string{"example.com", "www.example.com"},
			canonicalHost: "www.example.com",
			expectError:   false,
		},
		{
			name:          "canonical host not in hosts list",
			hosts:         []string{"example.com", "www.example.com"},
			canonicalHost: "api.example.com",
			expectError:   true,
			expectedError: "canonical-host 'api.example.com' must be present in the hosts list: [example.com www.example.com]",
		},
		{
			name:          "canonical host empty with hosts",
			hosts:         []string{"example.com", "www.example.com"},
			canonicalHost: "",
			expectError:   false,
		},
		{
			name:          "canonical host with no hosts",
			hosts:         []string{},
			canonicalHost: "example.com",
			expectError:   false,
		},
		{
			name:          "both canonical host and hosts empty",
			hosts:         []string{},
			canonicalHost: "",
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newDeployCommand()

			cmd.args.ServiceOptions.Hosts = tt.hosts
			cmd.args.ServiceOptions.CanonicalHost = tt.canonicalHost
			cmd.args.ServiceOptions.TLSEnabled = false

			mockCmd := &cobra.Command{}

			err := cmd.preRun(mockCmd, []string{"test-service"})

			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDeployCommand_TLSPolicy(t *testing.T) {
	preRun := func(t *testing.T, flags ...string) (*deployCommand, error) {
		t.Helper()

		cmd := newDeployCommand()
		require.NoError(t, cmd.cmd.ParseFlags(append([]string{"--target", "web:3000", "--host", "example.com"}, flags...)))

		return cmd, cmd.preRun(cmd.cmd, []string{"test-service"})
	}

	t.Run("uses the default policy when not specified", func(t *testing.T) {
		cmd, err := preRun(t)
		require.NoError(t, err)
		assert.Equal(t, server.DefaultTLSPolicy, cmd.args.ServiceOptions.TLSPolicy)

		cmd, err = preRun(t, "--tls")
		require.NoError(t, err)
		assert.Equal(t, server.DefaultTLSPolicy, cmd.args.ServiceOptions.TLSPolicy)
	})

	t.Run("accepts a policy when TLS is enabled", func(t *testing.T) {
		cmd, err := preRun(t, "--tls", "--tls-policy", "tls12")
		require.NoError(t, err)
		assert.Equal(t, server.TLSPolicyTLS12, cmd.args.ServiceOptions.TLSPolicy)

		cmd, err = preRun(t, "--tls", "--tls-policy", "tls13")
		require.NoError(t, err)
		assert.Equal(t, server.TLSPolicyTLS13, cmd.args.ServiceOptions.TLSPolicy)
	})

	t.Run("rejects a policy when TLS is not enabled", func(t *testing.T) {
		_, err := preRun(t, "--tls-policy", "tls12")
		require.ErrorContains(t, err, "tls-policy can only be set when TLS is enabled")

		_, err = preRun(t, "--tls-policy", "tls13")
		require.ErrorContains(t, err, "tls-policy can only be set when TLS is enabled")
	})

	t.Run("rejects an unknown policy", func(t *testing.T) {
		_, err := preRun(t, "--tls", "--tls-policy", "tls11")
		require.ErrorContains(t, err, "unknown TLS policy 'tls11'")
		require.ErrorIs(t, err, server.ErrServiceOptionsInvalid)
	})
}

func TestDeployCommand_ReplaceRequestID(t *testing.T) {
	cmd := newDeployCommand()
	require.NoError(t, cmd.cmd.ParseFlags([]string{"--target", "web:3000"}))
	assert.False(t, cmd.args.ServiceOptions.ReplaceRequestID)

	cmd = newDeployCommand()
	require.NoError(t, cmd.cmd.ParseFlags([]string{"--target", "web:3000", "--replace-request-id"}))
	assert.True(t, cmd.args.ServiceOptions.ReplaceRequestID)
}
