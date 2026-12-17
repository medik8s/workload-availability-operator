package tlspolicy

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/cert"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1 "github.com/openshift/api/config/v1"
)

func TestLivePolicy(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := configv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	api := &configv1.APIServer{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
	api.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(api).Build()
	policy, err := Load(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}

	var servingCert atomic.Pointer[tls.Certificate]
	renew := func() {
		certPEM, keyPEM, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		servingCert.Store(&pair)
	}
	renew()

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	policy.Configure(server.TLS)
	server.TLS.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return servingCert.Load(), nil
	}
	server.StartTLS()
	// httptest adds its default certificate. A client SNI value makes Go use GetCertificate.
	defer server.Close()

	connect := func(version uint16) (tls.ConnectionState, error) {
		t.Helper()
		conn, err := tls.DialWithDialer(&net.Dialer{}, "tcp", server.Listener.Addr().String(), &tls.Config{
			// This test checks negotiation and certificate renewal with self-signed certificates.
			InsecureSkipVerify: true, //nolint:gosec
			ServerName:         "localhost",
			MinVersion:         version,
			MaxVersion:         version,
			NextProtos:         []string{"h2", "http/1.1"},
		})
		if err != nil {
			return tls.ConnectionState{}, err
		}
		defer func() { _ = conn.Close() }()
		return conn.ConnectionState(), nil
	}
	update := func() error {
		t.Helper()
		if err := reader.Update(ctx, api); err != nil {
			t.Fatal(err)
		}
		return policy.refresh(ctx, reader)
	}

	if _, err := connect(tls.VersionTLS12); err != nil {
		t.Fatalf("default adherence should preserve TLS 1.2: %v", err)
	}
	api.Spec.TLSAdherence = configv1.TLSAdherencePolicyStrictAllComponents
	if err := update(); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(tls.VersionTLS12); err == nil {
		t.Fatal("modern profile should reject TLS 1.2")
	}
	renew()
	state, err := connect(tls.VersionTLS13)
	if err != nil {
		t.Fatal(err)
	}
	if state.NegotiatedProtocol != "http/1.1" || !state.PeerCertificates[0].Equal(servingCert.Load().Leaf) {
		t.Fatalf("expected HTTP/1.1 and the renewed certificate, got protocol %q", state.NegotiatedProtocol)
	}

	api.Spec.TLSSecurityProfile.Type = configv1.TLSProfileCustomType
	if err := update(); err == nil {
		t.Fatal("invalid enforced profile must fail validation")
	}
	if _, err := Load(ctx, reader); err == nil {
		t.Fatal("invalid enforced profile must prevent startup")
	}
	if _, err := connect(tls.VersionTLS12); err == nil {
		t.Fatal("invalid update must retain the last valid profile")
	}

	api.Spec.TLSSecurityProfile.Custom = &configv1.CustomTLSProfile{
		TLSProfileSpec: configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS12,
			Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
			Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1},
		},
	}
	if err := update(); err != nil {
		t.Fatal(err)
	}
	state, err = connect(tls.VersionTLS12)
	if err != nil {
		t.Fatal(err)
	}
	if state.CipherSuite != tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 || state.CurveID != tls.CurveP256 {
		t.Fatalf("expected custom cipher and curve, got %#x and %v", state.CipherSuite, state.CurveID)
	}

	api.Spec.TLSAdherence = configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly
	if err := update(); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(tls.VersionTLS12); err != nil {
		t.Fatalf("legacy adherence should restore defaults: %v", err)
	}
}

type failingReader struct {
	client.Reader
	err error
}

func (r failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func TestLoadStartupErrors(t *testing.T) {
	policy, err := Load(t.Context(), failingReader{err: &meta.NoKindMatchError{}})
	if policy != nil || err != nil {
		t.Fatalf("missing OpenShift API should use defaults: %v, %v", policy, err)
	}
	for _, readErr := range []error{context.DeadlineExceeded, errors.New("forbidden")} {
		if _, err := Load(t.Context(), failingReader{err: readErr}); !errors.Is(err, readErr) {
			t.Fatalf("expected %v to stop startup, got %v", readErr, err)
		}
	}
}
