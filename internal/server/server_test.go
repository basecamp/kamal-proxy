package server

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"testing"

	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/cryptobyte"
)

func TestServer_Deploying(t *testing.T) {
	target := testTarget(t, func(w http.ResponseWriter, r *http.Request) {})
	server := testServer(t, true)

	testDeployTarget(t, target, server, defaultServiceOptions)

	resp, err := http.Get(fmt.Sprintf("http://localhost:%d/", server.HttpPort()))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestServer_PathPrefixRoutingUsesCleanedPath(t *testing.T) {
	root := testTarget(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("root " + r.RequestURI))
	})
	admin := testTarget(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("admin " + r.RequestURI))
	})
	server := testServer(t, false)

	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"example.com"}
	testDeployTargetAs(t, "root", root, server, serviceOptions)
	serviceOptions.PathPrefixes = []string{"/admin"}
	testDeployTargetAs(t, "admin", admin, server, serviceOptions)

	serviceOptions = defaultServiceOptions
	serviceOptions.Hosts = []string{"strip.example.com"}
	testDeployTargetAs(t, "strip-root", root, server, serviceOptions)
	serviceOptions.PathPrefixes = []string{"/admin"}
	serviceOptions.StripPrefix = true
	testDeployTargetAs(t, "strip-admin", admin, server, serviceOptions)

	// Sent over a raw connection, as the Go HTTP client would clean some of
	// these paths before sending them.
	request := func(method, target, host string) (int, string) {
		conn, err := net.Dial("tcp", fmt.Sprintf("localhost:%d", server.HttpPort()))
		require.NoError(t, err)
		defer conn.Close()

		fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", method, target, host)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	get := func(target string) string {
		_, body := request(http.MethodGet, target, "example.com")
		return body
	}

	assert.Equal(t, "admin /admin/x", get("/admin/x"))
	assert.Equal(t, "admin //admin/x", get("//admin/x"))
	assert.Equal(t, "admin /./admin/x", get("/./admin/x"))
	assert.Equal(t, "admin /other/../admin/x", get("/other/../admin/x"))
	assert.Equal(t, "admin /other/%2E%2E/admin/x", get("/other/%2E%2E/admin/x"))
	assert.Equal(t, "root /admin%5C..%5Cx", get("/admin\\..\\x"))
	assert.Equal(t, "root /admin/../x", get("/admin/../x"))
	assert.Equal(t, "admin //admin/x", get("http://example.com//admin/x"))

	getStripped := func(target string) string {
		_, body := request(http.MethodGet, target, "strip.example.com")
		return body
	}

	assert.Equal(t, "admin /x?a=/../b", getStripped("/admin/x?a=/../b"))
	assert.Equal(t, "admin /x", getStripped("//admin/x"))
	assert.Equal(t, "admin /x/y/", getStripped("/admin/./x//y/"))
	assert.Equal(t, "admin /a/b/c", getStripped("/admin/a%2Fb/c"))
	assert.Equal(t, "admin /a%20b", getStripped("/admin/a%20b"))
	assert.Equal(t, "root /admin/%2e%2e/x", getStripped("/admin/%2e%2e/x"))
	assert.Equal(t, "root /admin/..%2f..%2fsecret", getStripped("/admin/..%2f..%2fsecret"))

	// Go's server answers "OPTIONS *" itself, without proxying it.
	statusCode, body := request(http.MethodOptions, "*", "example.com")
	assert.Equal(t, http.StatusOK, statusCode)
	assert.Empty(t, body)
}

func TestServer_DeployingHTTPS(t *testing.T) {
	startDeployment := func(http3Enabled bool) *Server {
		target := testTarget(t, func(w http.ResponseWriter, r *http.Request) {})
		server := testServer(t, http3Enabled)

		certPath, keyPath := prepareTestCertificateFiles(t)
		serviceOptions := defaultServiceOptions
		serviceOptions.Hosts = []string{"localhost"}
		serviceOptions.TLSEnabled = true
		serviceOptions.TLSCertificatePath = certPath
		serviceOptions.TLSPrivateKeyPath = keyPath
		serviceOptions.TLSRedirect = true

		testDeployTarget(t, target, server, serviceOptions)
		return server
	}

	t.Run("with HTTP/3 enabled", func(t *testing.T) {
		server := startDeployment(true)

		t.Run("http/1.1", func(t *testing.T) {
			resp, err := testRequestUsingHTTP11(t, server)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "HTTP/1.1", resp.Proto)

			assert.Contains(t, resp.Header.Get("Alt-Svc"), "h3")
			assert.Contains(t, resp.Header.Get("Alt-Svc"), fmt.Sprintf(":%d", server.HttpsPort()))
		})

		t.Run("http/2", func(t *testing.T) {
			resp, err := testRequestUsingHTTP2(t, server)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "HTTP/2.0", resp.Proto)

			assert.Contains(t, resp.Header.Get("Alt-Svc"), "h3")
			assert.Contains(t, resp.Header.Get("Alt-Svc"), fmt.Sprintf(":%d", server.HttpsPort()))
		})

		t.Run("http/3", func(t *testing.T) {
			resp, err := testRequestUsingHTTP3(t, server)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "HTTP/3.0", resp.Proto)

			assert.Empty(t, resp.Header.Get("Alt-Svc"))
		})
	})

	t.Run("with HTTP/3 disabled", func(t *testing.T) {
		server := startDeployment(false)

		t.Run("http/1.1", func(t *testing.T) {
			resp, err := testRequestUsingHTTP11(t, server)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "HTTP/1.1", resp.Proto)

			assert.Empty(t, resp.Header.Get("Alt-Svc"))
		})

		t.Run("http/2", func(t *testing.T) {
			resp, err := testRequestUsingHTTP2(t, server)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "HTTP/2.0", resp.Proto)

			assert.Empty(t, resp.Header.Get("Alt-Svc"))
		})

		t.Run("http/3", func(t *testing.T) {
			// Ensure we don't already have a UDP listener for HTTP/3
			addr := fmt.Sprintf(":%d", server.HttpsPort())
			con, err := net.ListenPacket("udp", addr)
			require.NoError(t, err)
			con.Close()
		})
	})
}

// Helpers

func testDeployTarget(tb testing.TB, target *Target, server *Server, serviceOptions ServiceOptions) {
	tb.Helper()
	testDeployTargetAs(tb, "", target, server, serviceOptions)
}

func testDeployTargetAs(tb testing.TB, service string, target *Target, server *Server, serviceOptions ServiceOptions) {
	tb.Helper()
	var result bool
	err := server.commandHandler.Deploy(DeployArgs{
		Service:           service,
		TargetURLs:        []string{target.Address()},
		DeploymentOptions: defaultDeploymentOptions,
		ServiceOptions:    serviceOptions,
		TargetOptions:     defaultTargetOptions,
	}, &result)

	require.NoError(tb, err)
}

func testRequestUsingHTTP11(tb testing.TB, server *Server) (*http.Response, error) {
	tb.Helper()
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}

	return testRequestUsingTransport(server, transport)
}

func testRequestUsingHTTP2(tb testing.TB, server *Server) (*http.Response, error) {
	tb.Helper()
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
		ForceAttemptHTTP2: true,
	}

	return testRequestUsingTransport(server, transport)
}

func testRequestUsingHTTP3(tb testing.TB, server *Server) (*http.Response, error) {
	tb.Helper()
	transport := &http3.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
			NextProtos:         []string{"h3"},
		},
	}
	tb.Cleanup(func() { _ = transport.Close() })

	return testRequestUsingTransport(server, transport)
}

func testRequestUsingTransport(server *Server, transport http.RoundTripper) (*http.Response, error) {
	client := &http.Client{
		Transport: transport,
	}

	uri := fmt.Sprintf("https://localhost:%d/", server.HttpsPort())
	return client.Get(uri)
}

func TestHTTPSTLSConfig_AEADOnly(t *testing.T) {
	config := httpsTLSConfig(nil, nil)

	assert.Equal(t, uint16(tls.VersionTLS12), config.MinVersion)
	assert.NotEmpty(t, config.CipherSuites)
	for _, id := range config.CipherSuites {
		assert.NotContains(t, tls.CipherSuiteName(id), "CBC", "CBC-mode suites must not be offered")
	}
	assert.Contains(t, config.NextProtos, acme.ALPNProto, "the ACME TLS-ALPN challenge must keep working")
}

func TestServer_HTTPSRejectsCBCCipherSuites(t *testing.T) {
	target := testTarget(t, func(w http.ResponseWriter, r *http.Request) {})
	server := testServer(t, false)

	certPath, keyPath := prepareTestCertificateFiles(t)
	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"localhost"}
	serviceOptions.TLSEnabled = true
	serviceOptions.TLSCertificatePath = certPath
	serviceOptions.TLSPrivateKeyPath = keyPath

	testDeployTarget(t, target, server, serviceOptions)

	dialTLS12 := func(suites []uint16) error {
		conn, err := tls.Dial("tcp", fmt.Sprintf("localhost:%d", server.HttpsPort()), &tls.Config{
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS12,
			MaxVersion:         tls.VersionTLS12,
			CipherSuites:       suites,
		})
		if err == nil {
			_ = conn.Close()
		}
		return err
	}

	t.Run("refuses a TLS 1.2 client that only offers CBC suites", func(t *testing.T) {
		err := dialTLS12([]uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
			tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		})
		require.Error(t, err)
	})

	t.Run("still negotiates an AEAD suite on TLS 1.2", func(t *testing.T) {
		err := dialTLS12([]uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		})
		require.NoError(t, err)
	})
}

func TestServer_TLSPolicy(t *testing.T) {
	server := testServer(t, false)
	certPath, keyPath := prepareTestCertificateFiles(t)

	deploy := func(name, host string, configure func(*ServiceOptions)) {
		target := testTarget(t, func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(name))
		})
		serviceOptions := defaultServiceOptions
		serviceOptions.Hosts = []string{host}
		configure(&serviceOptions)

		testDeployTargetAs(t, name, target, server, serviceOptions)
	}

	withPolicy := func(policy TLSPolicy) func(*ServiceOptions) {
		return func(serviceOptions *ServiceOptions) {
			serviceOptions.TLSEnabled = true
			serviceOptions.TLSCertificatePath = certPath
			serviceOptions.TLSPrivateKeyPath = keyPath
			serviceOptions.TLSPolicy = policy
		}
	}

	withPathPrefix := func(pathPrefix string) func(*ServiceOptions) {
		return func(serviceOptions *ServiceOptions) {
			serviceOptions.PathPrefixes = []string{pathPrefix}
		}
	}

	deploy("unspecified", "unspecified.example.com", withPolicy(""))
	deploy("tls12", "tls12.example.com", withPolicy(TLSPolicyTLS12))
	deploy("tls13", "tls13.example.com", withPolicy(TLSPolicyTLS13))
	deploy("tls13-api", "tls13.example.com", withPathPrefix("/api"))

	get := func(serverName, host, path string, maxVersion uint16) (*http.Response, error) {
		transport := &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				ServerName:         serverName,
				MaxVersion:         maxVersion,
			},
		}
		t.Cleanup(transport.CloseIdleConnections)

		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d%s", server.HttpsPort(), path), nil)
		require.NoError(t, err)
		req.Host = host

		return (&http.Client{Transport: transport}).Do(req)
	}

	t.Run("accepts TLS 1.2 when no policy is specified", func(t *testing.T) {
		resp, err := get("unspecified.example.com", "unspecified.example.com", "/", tls.VersionTLS12)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, uint16(tls.VersionTLS12), resp.TLS.Version)
	})

	t.Run("accepts TLS 1.2 with the tls12 policy", func(t *testing.T) {
		resp, err := get("tls12.example.com", "tls12.example.com", "/", tls.VersionTLS12)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, uint16(tls.VersionTLS12), resp.TLS.Version)
	})

	t.Run("prefers TLS 1.3 with the tls12 policy", func(t *testing.T) {
		resp, err := get("tls12.example.com", "tls12.example.com", "/", 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, uint16(tls.VersionTLS13), resp.TLS.Version)
	})

	t.Run("refuses the TLS 1.2 handshake with the tls13 policy", func(t *testing.T) {
		_, err := get("tls13.example.com", "tls13.example.com", "/", tls.VersionTLS12)
		require.ErrorContains(t, err, "remote error: tls")
	})

	t.Run("accepts TLS 1.3 with the tls13 policy", func(t *testing.T) {
		resp, err := get("tls13.example.com", "tls13.example.com", "/", 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, uint16(tls.VersionTLS13), resp.TLS.Version)
	})

	t.Run("accepts TLS 1.3 for a path on a tls13 host", func(t *testing.T) {
		resp, err := get("tls13.example.com", "tls13.example.com", "/api", 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "tls13-api", string(body))
	})

	t.Run("refuses the TLS 1.2 handshake for a path on a tls13 host", func(t *testing.T) {
		_, err := get("tls13.example.com", "tls13.example.com", "/api", tls.VersionTLS12)
		require.ErrorContains(t, err, "remote error: tls")
	})

	t.Run("refuses TLS 1.2 requests that reach a tls13 host through another server name", func(t *testing.T) {
		resp, err := get("tls12.example.com", "tls13.example.com", "/", tls.VersionTLS12)
		require.NoError(t, err)
		assert.Equal(t, http.StatusMisdirectedRequest, resp.StatusCode)

		resp, err = get("tls12.example.com", "tls13.example.com", "/api", tls.VersionTLS12)
		require.NoError(t, err)
		assert.Equal(t, http.StatusMisdirectedRequest, resp.StatusCode)
	})

	t.Run("accepts TLS 1.3 requests that reach a tls13 host through another server name", func(t *testing.T) {
		resp, err := get("tls12.example.com", "tls13.example.com", "/", 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("refuses a TLS 1.2 handshake from a legacy hello that offers TLS 1.3", func(t *testing.T) {
		assert.Equal(t, recordTypeAlert, sendLegacyClientHello(t, server.HttpsPort(), "tls13.example.com"))
	})

	t.Run("accepts a TLS 1.2 handshake from a legacy hello with the tls12 policy", func(t *testing.T) {
		assert.Equal(t, recordTypeHandshake, sendLegacyClientHello(t, server.HttpsPort(), "tls12.example.com"))
	})
}

func TestServer_TLSPolicyWithoutServerNameOrForWildcardHost(t *testing.T) {
	server := testServer(t, false)
	certPath, keyPath := prepareTestCertificateFiles(t)

	for _, host := range []string{"tls13.example.com", "*.tls13.example.com"} {
		target := testTarget(t, func(w http.ResponseWriter, r *http.Request) {})
		serviceOptions := defaultServiceOptions
		serviceOptions.Hosts = []string{host}
		serviceOptions.TLSEnabled = true
		serviceOptions.TLSCertificatePath = certPath
		serviceOptions.TLSPrivateKeyPath = keyPath
		serviceOptions.TLSPolicy = TLSPolicyTLS13
		testDeployTargetAs(t, host, target, server, serviceOptions)
	}

	get := func(serverName string, maxVersion uint16) (*http.Response, error) {
		transport := &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				ServerName:         serverName,
				MaxVersion:         maxVersion,
			},
		}
		t.Cleanup(transport.CloseIdleConnections)

		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://127.0.0.1:%d/", server.HttpsPort()), nil)
		require.NoError(t, err)
		req.Host = "tls13.example.com"

		return (&http.Client{Transport: transport}).Do(req)
	}

	t.Run("refuses the TLS 1.2 handshake without a server name", func(t *testing.T) {
		_, err := get("", tls.VersionTLS12)
		require.ErrorContains(t, err, "remote error: tls")
	})

	t.Run("accepts TLS 1.3 without a server name", func(t *testing.T) {
		resp, err := get("", 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("refuses the TLS 1.2 handshake for a wildcard host", func(t *testing.T) {
		_, err := get("app.tls13.example.com", tls.VersionTLS12)
		require.ErrorContains(t, err, "remote error: tls")
	})

	t.Run("accepts TLS 1.3 for a wildcard host", func(t *testing.T) {
		resp, err := get("app.tls13.example.com", 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
}

const (
	recordTypeAlert     byte = 21
	recordTypeHandshake byte = 22
)

func sendLegacyClientHello(t *testing.T, port int, serverName string) byte {
	t.Helper()

	var hello cryptobyte.Builder
	hello.AddUint8(1)
	hello.AddUint24LengthPrefixed(func(b *cryptobyte.Builder) {
		b.AddUint16(tls.VersionTLS13)
		b.AddBytes(make([]byte, 32))
		b.AddUint8(0)
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
			b.AddUint16(tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256)
			b.AddUint16(tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256)
		})
		b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint8(0) })
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
			addExtension := func(id uint16, body func(*cryptobyte.Builder)) {
				b.AddUint16(id)
				b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { body(b) })
			}

			addExtension(0, func(b *cryptobyte.Builder) {
				b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
					b.AddUint8(0)
					b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes([]byte(serverName)) })
				})
			})
			addExtension(10, func(b *cryptobyte.Builder) {
				b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
					b.AddUint16(uint16(tls.X25519))
					b.AddUint16(uint16(tls.CurveP256))
				})
			})
			addExtension(11, func(b *cryptobyte.Builder) {
				b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) { b.AddUint8(0) })
			})
			addExtension(13, func(b *cryptobyte.Builder) {
				b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
					for _, scheme := range []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256, tls.PSSWithSHA256, tls.PKCS1WithSHA256} {
						b.AddUint16(uint16(scheme))
					}
				})
			})
		})
	})

	var record cryptobyte.Builder
	record.AddUint8(recordTypeHandshake)
	record.AddUint16(tls.VersionTLS12)
	record.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) { b.AddBytes(hello.BytesOrPanic()) })

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.Write(record.BytesOrPanic())
	require.NoError(t, err)

	response := make([]byte, 1)
	_, err = io.ReadFull(conn, response)
	require.NoError(t, err)

	return response[0]
}

func TestServer_BufferedResponseForwardsInformationalResponses(t *testing.T) {
	target := testTarget(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/form" {
			return
		}

		w.Header().Set("Link", "</style.css>; rel=preload; as=style")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")

		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusUnprocessableEntity)
		w.Write([]byte("invalid"))
	})
	server := testServer(t, true)

	certPath, keyPath := prepareTestCertificateFiles(t)
	serviceOptions := defaultServiceOptions
	serviceOptions.Hosts = []string{"localhost"}
	serviceOptions.TLSEnabled = true
	serviceOptions.TLSCertificatePath = certPath
	serviceOptions.TLSPrivateKeyPath = keyPath

	targetOptions := defaultTargetOptions
	targetOptions.BufferResponses = true
	targetOptions.MaxMemoryBufferSize = DefaultMaxMemoryBufferSize

	var result bool
	require.NoError(t, server.commandHandler.Deploy(DeployArgs{
		TargetURLs:        []string{target.Address()},
		DeploymentOptions: defaultDeploymentOptions,
		ServiceOptions:    serviceOptions,
		TargetOptions:     targetOptions,
	}, &result))

	http3Transport := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h3"}}}
	t.Cleanup(func() { _ = http3Transport.Close() })

	transports := []struct {
		proto     string
		transport http.RoundTripper
	}{
		{"HTTP/1.1", &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}},
		{"HTTP/2.0", &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: true}},
		{"HTTP/3.0", http3Transport},
	}

	for _, tc := range transports {
		proto, transport := tc.proto, tc.transport
		t.Run(proto, func(t *testing.T) {
			var informational []int
			var link string
			trace := &httptrace.ClientTrace{
				Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
					informational = append(informational, code)
					link = header.Get("Link")
					return nil
				},
			}

			uri := fmt.Sprintf("https://localhost:%d/form", server.HttpsPort())
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, uri, nil)
			require.NoError(t, err)

			resp, err := (&http.Client{Transport: transport}).Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			assert.Equal(t, proto, resp.Proto)
			assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
			assert.Equal(t, "invalid", string(body))
			assert.Equal(t, []int{http.StatusEarlyHints}, informational)
			assert.Equal(t, "</style.css>; rel=preload; as=style", link)
			assert.Empty(t, resp.Header.Get("Link"), "informational headers should not carry over")
		})
	}
}
