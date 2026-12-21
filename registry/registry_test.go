package registry

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/dcontext"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/sirupsen/logrus"
	"go.yaml.in/yaml/v2"
)

// Tests to ensure nextProtos returns the correct protocols when:
// * config.HTTP.HTTP2.Disabled is not explicitly set => [h2 http/1.1]
// * config.HTTP.HTTP2.Disabled is explicitly set to false [h2 http/1.1]
// * config.HTTP.HTTP2.Disabled is explicitly set to true [http/1.1]
func TestNextProtos(t *testing.T) {
	config := &configuration.Configuration{}
	protos := nextProtos(config)
	if !reflect.DeepEqual(protos, []string{"h2", "http/1.1"}) {
		t.Fatalf("expected protos to equal [h2 http/1.1], got %s", protos)
	}
	config.HTTP.HTTP2.Disabled = false
	protos = nextProtos(config)
	if !reflect.DeepEqual(protos, []string{"h2", "http/1.1"}) {
		t.Fatalf("expected protos to equal [h2 http/1.1], got %s", protos)
	}
	config.HTTP.HTTP2.Disabled = true
	protos = nextProtos(config)
	if !reflect.DeepEqual(protos, []string{"http/1.1"}) {
		t.Fatalf("expected protos to equal [http/1.1], got %s", protos)
	}
}

func TestServerProtocols(t *testing.T) {
	tests := []struct {
		name          string
		h2cEnabled    bool
		http2Disabled bool
		wantNil       bool
		wantHTTP2     bool
	}{
		{
			name:    "default protocols",
			wantNil: true,
		},
		{
			name:       "h2c enabled",
			h2cEnabled: true,
			wantHTTP2:  true,
		},
		{
			name:          "h2c enabled with tls http2 disabled",
			h2cEnabled:    true,
			http2Disabled: true,
			wantHTTP2:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &configuration.Configuration{}
			config.HTTP.H2C.Enabled = tt.h2cEnabled
			config.HTTP.HTTP2.Disabled = tt.http2Disabled

			protocols := serverProtocols(config)
			if tt.wantNil {
				if protocols != nil {
					t.Fatalf("expected nil protocols, got %s", protocols)
				}
				return
			}
			if protocols == nil {
				t.Fatal("expected protocols, got nil")
				return
			}
			if !protocols.HTTP1() {
				t.Fatal("expected HTTP/1 to be enabled")
			}
			if got := protocols.HTTP2(); got != tt.wantHTTP2 {
				t.Fatalf("HTTP/2 enabled = %v, want %v", got, tt.wantHTTP2)
			}
			if !protocols.UnencryptedHTTP2() {
				t.Fatal("expected unencrypted HTTP/2 to be enabled")
			}
		})
	}
}

type registryTLSConfig struct {
	cipherSuites    []string
	certificatePath string
	privateKeyPath  string
	certificate     *tls.Certificate
}

// freeTCPAddr reserves an ephemeral local TCP address for tests so we do not
// collide with a developer registry already bound to :5000/:5001.
func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return addr
}

func setupRegistry(tlsCfg *registryTLSConfig, addr string) (*Registry, error) {
	config := &configuration.Configuration{}
	config.HTTP.Addr = addr
	config.HTTP.DrainTimeout = time.Duration(10) * time.Second
	if tlsCfg != nil {
		config.HTTP.TLS.CipherSuites = tlsCfg.cipherSuites
		config.HTTP.TLS.Certificate = tlsCfg.certificatePath
		config.HTTP.TLS.Key = tlsCfg.privateKeyPath
	}
	config.Storage = map[string]configuration.Parameters{"inmemory": map[string]any{}}
	return NewRegistry(context.Background(), config)
}

func TestNewRegistryRejectsMissingStorage(t *testing.T) {
	_, err := NewRegistry(t.Context(), &configuration.Configuration{})
	if err == nil || !strings.Contains(err.Error(), "no storage configuration") {
		t.Fatalf("expected missing storage error, got %v", err)
	}
}

func TestNewRegistryRejectsConflictingAuth(t *testing.T) {
	_, err := NewRegistry(t.Context(), &configuration.Configuration{
		Storage: configuration.Storage{"inmemory": {}},
		Auth:    configuration.Auth{"none": {}, "htpasswd": {}},
	})
	if err == nil || !strings.Contains(err.Error(), "multiple auth providers") {
		t.Fatalf("expected conflicting auth providers error, got %v", err)
	}
}

func TestNewRegistryRejectsInvalidTrustedRealms(t *testing.T) {
	for _, tc := range []struct {
		name, remote, realm, wantErr string
	}{
		{"missing upstream", "", "https://issuer.example", "proxy.remoteurl"},
		{"HTTP upstream", "http://registry.example", "https://issuer.example", "proxy.remoteurl"},
		{"invalid realm", "https://registry.example", "https://issuer.example?secret", "proxy.trustedrealms[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &configuration.Configuration{
				Storage: configuration.Storage{"inmemory": {}},
				Proxy:   configuration.Proxy{RemoteURL: tc.remote, TrustedRealms: []string{tc.realm}},
			}
			_, err := NewRegistry(t.Context(), cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("expected an error identifying %s without exposing credentials, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRegistryReadHeaderTimeout(t *testing.T) {
	registry, err := setupRegistry(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Shutdown(t.Context())

	if got := registry.server.ReadHeaderTimeout; got != 5*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 5s", got)
	}
	if got := registry.server.ReadTimeout; got != 0 {
		t.Errorf("ReadTimeout = %v, want 0 for blob uploads", got)
	}
}

func TestGracefulShutdown(t *testing.T) {
	addr := freeTCPAddr(t)
	registry, err := setupRegistry(nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	// run registry server
	errchan := make(chan error, 1)
	go func() {
		errchan <- registry.ListenAndServe()
	}()
	select {
	case err = <-errchan:
		t.Fatalf("Error listening: %v", err)
	default:
	}

	// Wait for some unknown random time for server to start listening
	time.Sleep(3 * time.Second)

	// Establish connection
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}

	// Send a complete, valid HTTP/1.1 request
	_, err = fmt.Fprintf(conn, "GET /v2/ HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
	if err != nil {
		t.Fatal(err)
	}
	// Give server time to receive and start processing the request
	time.Sleep(100 * time.Millisecond)
	// send stop signal
	registry.quit <- os.Interrupt
	// wait for shutdown to begin
	time.Sleep(100 * time.Millisecond)

	// try connecting again - it should be rejected during graceful shutdown
	conn2, err := net.Dial("tcp", addr)
	if err == nil {
		conn2.Close()
		t.Fatal("Managed to connect after stopping.")
	}

	// Verify the original connection's request completes successfully
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("Expected status 200 OK, got: %s ", resp.Status)
	}
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "{}" {
		t.Error("Body is not {}; ", string(body))
	}
}

func TestGetCipherSuite(t *testing.T) {
	resp, err := getCipherSuites([]string{"TLS_RSA_WITH_AES_128_CBC_SHA"})
	if err != nil || len(resp) != 1 || resp[0] != tls.TLS_RSA_WITH_AES_128_CBC_SHA {
		t.Errorf("expected cipher suite %q, got %q",
			"TLS_RSA_WITH_AES_128_CBC_SHA",
			strings.Join(getCipherSuiteNames(resp), ","),
		)
	}

	resp, err = getCipherSuites([]string{
		"TLS_RSA_WITH_AES_128_CBC_SHA",
		"TLS_AES_128_GCM_SHA256",
	})
	if err != nil || len(resp) != 2 ||
		resp[0] != tls.TLS_RSA_WITH_AES_128_CBC_SHA || resp[1] != tls.TLS_AES_128_GCM_SHA256 {
		t.Errorf("expected cipher suites %q, got %q",
			"TLS_RSA_WITH_AES_128_CBC_SHA,TLS_AES_128_GCM_SHA256",
			strings.Join(getCipherSuiteNames(resp), ","),
		)
	}

	_, err = getCipherSuites([]string{"TLS_RSA_WITH_AES_128_CBC_SHA", "bad_input"})
	if err == nil {
		t.Error("did not return expected error about unknown cipher suite")
	}

	insecureCipherSuites := []string{
		"TLS_RSA_WITH_RC4_128_SHA",
		"TLS_RSA_WITH_AES_128_CBC_SHA256",
		"TLS_ECDHE_ECDSA_WITH_RC4_128_SHA",
		"TLS_ECDHE_RSA_WITH_RC4_128_SHA",
		"TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256",
		"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256",
	}

	for _, suite := range insecureCipherSuites {
		_, err = getCipherSuites([]string{suite})
		if err == nil {
			t.Errorf("Unexpected insecure cipher suite: %s", suite)
		}
	}
}

func buildRegistryTLSConfig(name, keyType string, cipherSuites []string) (*registryTLSConfig, error) {
	var priv any
	var pub crypto.PublicKey
	var err error
	switch keyType {
	case "rsa":
		priv, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, fmt.Errorf("failed to create rsa private key: %v", err)
		}
		rsaKey := priv.(*rsa.PrivateKey)
		pub = rsaKey.Public()
	case "ecdsa":
		priv, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("failed to create ecdsa private key: %v", err)
		}
		ecdsaKey := priv.(*ecdsa.PrivateKey)
		pub = ecdsaKey.Public()
	default:
		return nil, fmt.Errorf("unsupported key type: %v", keyType)
	}

	notBefore := time.Now()
	notAfter := notBefore.Add(time.Minute)
	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to create serial number: %v", err)
	}
	cert := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"registry_test"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
		IsCA:                  true,
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, &cert, &cert, pub, priv)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate: %v", err)
	}
	if _, err := os.Stat(os.TempDir()); os.IsNotExist(err) {
		if err := os.Mkdir(os.TempDir(), 1777); err != nil {
			return nil, fmt.Errorf("failed to create temp dir: %v", err)
		}
	}

	certPath := path.Join(os.TempDir(), name+".pem")
	certOut, err := os.Create(certPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create pem: %v", err)
	}
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: derBytes}); err != nil {
		return nil, fmt.Errorf("failed to write data to %s: %v", certPath, err)
	}
	if err := certOut.Close(); err != nil {
		return nil, fmt.Errorf("error closing %s: %v", certPath, err)
	}

	keyPath := path.Join(os.TempDir(), name+".key")
	keyOut, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s for writing: %v", keyPath, err)
	}
	privBytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("unable to marshal private key: %v", err)
	}
	if err := pem.Encode(keyOut, &pem.Block{Type: "PRIVATE KEY", Bytes: privBytes}); err != nil {
		return nil, fmt.Errorf("failed to write data to key.pem: %v", err)
	}
	if err := keyOut.Close(); err != nil {
		return nil, fmt.Errorf("error closing %s: %v", keyPath, err)
	}

	tlsCert := tls.Certificate{
		Certificate: [][]byte{derBytes},
		PrivateKey:  priv,
	}

	tlsTestCfg := registryTLSConfig{
		cipherSuites:    cipherSuites,
		certificatePath: certPath,
		privateKeyPath:  keyPath,
		certificate:     &tlsCert,
	}

	return &tlsTestCfg, nil
}

func TestRegistrySupportedCipherSuite(t *testing.T) {
	name := "registry_test_server_supported_cipher"
	cipherSuites := []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"}
	serverTLS, err := buildRegistryTLSConfig(name, "rsa", cipherSuites)
	if err != nil {
		t.Fatal(err)
	}

	addr := freeTCPAddr(t)
	registry, err := setupRegistry(serverTLS, addr)
	if err != nil {
		t.Fatal(err)
	}

	// run registry server
	errchan := make(chan error, 1)
	go func() {
		errchan <- registry.ListenAndServe()
	}()
	select {
	case err = <-errchan:
		t.Fatalf("Error listening: %v", err)
	default:
	}

	// Wait for some unknown random time for server to start listening
	time.Sleep(3 * time.Second)

	// send tls request with server supported cipher suite
	clientCipherSuites, err := getCipherSuites(cipherSuites)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS := tls.Config{
		InsecureSkipVerify: true,
		CipherSuites:       clientCipherSuites,
	}
	dialer := net.Dialer{
		Timeout: time.Second * 5,
	}
	conn, err := tls.DialWithDialer(&dialer, "tcp", addr, &clientTLS)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /v2/ HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Status != "200 OK" {
		t.Error("response status is not 200 OK: ", resp.Status)
	}
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "{}" {
		t.Error("Body is not {}; ", string(body))
	}

	// send stop signal
	registry.quit <- os.Interrupt
	time.Sleep(100 * time.Millisecond)
}

func TestRegistryUnsupportedCipherSuite(t *testing.T) {
	name := "registry_test_server_unsupported_cipher"
	serverTLS, err := buildRegistryTLSConfig(name, "rsa", []string{"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA358"})
	if err != nil {
		t.Fatal(err)
	}

	addr := freeTCPAddr(t)
	registry, err := setupRegistry(serverTLS, addr)
	if err != nil {
		t.Fatal(err)
	}

	// run registry server
	errchan := make(chan error, 1)
	go func() {
		errchan <- registry.ListenAndServe()
	}()
	select {
	case err = <-errchan:
		t.Fatalf("Error listening: %v", err)
	default:
	}

	// Wait for some unknown random time for server to start listening
	time.Sleep(3 * time.Second)

	// send tls request with server unsupported cipher suite
	clientTLS := tls.Config{
		InsecureSkipVerify: true,
		CipherSuites:       []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
	}
	dialer := net.Dialer{
		Timeout: time.Second * 5,
	}
	_, err = tls.DialWithDialer(&dialer, "tcp", addr, &clientTLS)
	if err == nil {
		t.Error("expected TLS connection to timeout")
	}

	// send stop signal
	registry.quit <- os.Interrupt
	time.Sleep(100 * time.Millisecond)
}

func TestConfigureLogging(t *testing.T) {
	yamlConfig := `---
log:
  level: warn
  fields:
    foo: bar
    baz: xyzzy
`

	var config configuration.Configuration
	err := yaml.Unmarshal([]byte(yamlConfig), &config)
	if err != nil {
		t.Fatal("failed to parse config: ", err)
	}

	ctx, err := configureLogging(context.Background(), &config)
	if err != nil {
		t.Fatal("failed to configure logging: ", err)
	}

	// Check that the log level was set to Warn.
	if logrus.IsLevelEnabled(logrus.InfoLevel) {
		t.Error("expected Info to be disabled, is enabled")
	}

	// Check that the returned context's logger includes the right fields.
	logger := dcontext.GetLogger(ctx)
	entry, ok := logger.(*logrus.Entry)
	if !ok {
		t.Fatalf("expected logger to be a *logrus.Entry, is: %T", entry)
	}
	val, ok := entry.Data["foo"].(string)
	if !ok || val != "bar" {
		t.Error("field foo not configured correctly; expected 'bar' got: ", val)
	}
	val, ok = entry.Data["baz"].(string)
	if !ok || val != "xyzzy" {
		t.Error("field baz not configured correctly; expected 'xyzzy' got: ", val)
	}

	// Get a logger for a new, empty context and make sure it also has the right fields.
	logger = dcontext.GetLogger(context.Background())
	entry, ok = logger.(*logrus.Entry)
	if !ok {
		t.Fatalf("expected logger to be a *logrus.Entry, is: %T", entry)
	}
	val, ok = entry.Data["foo"].(string)
	if !ok || val != "bar" {
		t.Error("field foo not configured correctly; expected 'bar' got: ", val)
	}
	val, ok = entry.Data["baz"].(string)
	if !ok || val != "xyzzy" {
		t.Error("field baz not configured correctly; expected 'xyzzy' got: ", val)
	}
}

func TestConfigureLoggingFormatterLogStash(t *testing.T) {
	_, err := configureLogging(t.Context(), &configuration.Configuration{
		Log: configuration.Log{
			Level:        "info",
			Formatter:    "logstash",
			ReportCaller: true,
		},
	})
	if err != nil {
		t.Fatal("failed to configure logging: ", err)
	}

	var buf bytes.Buffer
	logrus.SetOutput(&buf)
	t.Cleanup(func() {
		logrus.SetOutput(os.Stderr)
	})

	logger := dcontext.GetLogger(t.Context())
	logger.Info("test")

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}

	for _, field := range []string{"@timestamp", "message", "@version", "type", "function", "file"} {
		if _, ok := got[field]; !ok {
			t.Errorf("expected %q field", field)
		}
	}

	if got["message"] != "test" {
		t.Errorf(`message = %q, want "test"`, got["message"])
	}
	if got["@version"] != "1" {
		t.Errorf(`@version = %q, want "1"`, got["@version"])
	}
	if got["type"] != "log" {
		t.Errorf(`type = %q, want "log"`, got["type"])
	}

	for _, field := range []string{"time", "msg", "func"} {
		if _, ok := got[field]; ok {
			t.Errorf("unexpected %q field", field)
		}
	}
}

func TestConfigureLoggingFormatterLogStashFields(t *testing.T) {
	ctx, err := configureLogging(t.Context(), &configuration.Configuration{
		Log: configuration.Log{
			Level:     "info",
			Formatter: "logstash",
			Fields: map[string]any{
				"@version": "2",
				"type":     "registry",
			},
		},
	})
	if err != nil {
		t.Fatal("failed to configure logging: ", err)
	}

	entry, ok := dcontext.GetLogger(ctx).(*logrus.Entry)
	if !ok {
		t.Fatalf("expected logger to be a *logrus.Entry, got %T", entry)
	}

	if got := entry.Data["@version"]; got != "2" {
		t.Errorf(`@version = %q, want "2"`, got)
	}
	if got := entry.Data["type"]; got != "registry" {
		t.Errorf(`type = %q, want "registry"`, got)
	}
}

func TestAccessLogProxyHeaders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{name: "no headers", want: "192.0.2.10 "},
		{name: "x-forwarded-for", headers: map[string]string{"X-Forwarded-For": "203.0.113.7, 10.0.0.1"}, want: "203.0.113.7 "},
		{name: "x-real-ip", headers: map[string]string{"X-Real-Ip": "2001:db8::7"}, want: "2001:db8::7 "},
		{name: "invalid header", headers: map[string]string{"X-Forwarded-For": "not-an-ip"}, want: "192.0.2.10 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = r.RemoteAddr
			})
			var buf bytes.Buffer
			handler := accessLogHandler(&buf, app, true)

			r := httptest.NewRequest(http.MethodGet, "/v2/", nil)
			r.RemoteAddr = "192.0.2.10:51234"
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			handler.ServeHTTP(httptest.NewRecorder(), r)

			if !strings.HasPrefix(buf.String(), tc.want) {
				t.Errorf("access log line %q does not start with %q", buf.String(), tc.want)
			}
			if seen != "192.0.2.10:51234" {
				t.Errorf("wrapped handler saw RemoteAddr %q, want the original address", seen)
			}
		})
	}
}
