package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1 "github.com/openshift/api/config/v1"
)

func openShiftTestCRD(kind, singular, plural string) *apiextensionsv1.CustomResourceDefinition {
	group := configv1.GroupVersion.Group
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, Singular: singular, Plural: plural},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: configv1.GroupVersion.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr.To(true),
				}},
			}},
		},
	}
}

func startMainEnvWithTLSProfile(t *testing.T) (*mainEnv, client.Client, *configv1.APIServer) {
	t.Helper()
	env := startMainEnv(t, openShiftTestCRD("APIServer", "apiserver", "apiservers"),
		openShiftTestCRD("Infrastructure", "infrastructure", "infrastructures"))
	ctx := t.Context()
	cfg, err := clientcmd.BuildConfigFromFlags("", env.kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := configv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	server := &configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: configv1.APIServerSpec{
			TLSAdherence:       configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType},
		},
	}
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Status:     configv1.InfrastructureStatus{ControlPlaneTopology: configv1.HighlyAvailableTopologyMode},
	}
	if err := api.Create(ctx, server); err != nil {
		t.Fatal(err)
	}
	if err := api.Create(ctx, infra); err != nil {
		t.Fatal(err)
	}
	return env, api, server
}

func TestManagerReloadsTLSForBothReplicas(t *testing.T) {
	env, api, server := startMainEnvWithTLSProfile(t)
	ctx := t.Context()
	certDir := t.TempDir()
	writeServingCert(t, certDir)
	inventory := filepath.Join(t.TempDir(), "agents.txt")
	writeFile(t, inventory, []byte("fence_wao_listed\n"))
	startReplica := func() (*managerProcess, [2]string) {
		t.Helper()
		port := freePort(t)
		metricsAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
		process := env.start(t, "--leader-elect", "--health-probe-bind-address=127.0.0.1:0",
			"--far-agent-inventory="+inventory, "--webhook-cert-path="+certDir,
			"--metrics-cert-path="+certDir, "--metrics-bind-address="+metricsAddr,
			fmt.Sprintf("--webhook-port=%d", port))
		return process, [2]string{fmt.Sprintf("127.0.0.1:%d", port), metricsAddr}
	}
	first, firstAddresses := startReplica()
	lease := &coordinationv1.Lease{}
	leaseKey := client.ObjectKey{Namespace: testNamespace, Name: "72846991.medik8s.io"}
	waitForLeader := func(ctx context.Context) (bool, error) {
		if err := api.Get(ctx, leaseKey, lease); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return ptr.Deref(lease.Spec.HolderIdentity, "") != "", nil
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, waitForLeader); err != nil {
		t.Fatalf("first replica did not acquire the lease: %v\n%s", err, first.output)
	}
	leader := *lease.Spec.HolderIdentity
	second, secondAddresses := startReplica()
	addresses := append(firstAddresses[:], secondAddresses[:]...)

	connect := func(address string, version uint16, group tls.CurveID) (tls.ConnectionState, error) {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", address, &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // The suite uses a generated serving certificate.
			MinVersion:         version,
			MaxVersion:         version,
			CurvePreferences:   []tls.CurveID{group},
			NextProtos:         []string{"h2", "http/1.1"},
		})
		if err != nil {
			return tls.ConnectionState{}, err
		}
		defer func() { _ = conn.Close() }()
		return conn.ConnectionState(), nil
	}
	var renewedCert *x509.Certificate
	expectTLS := func(version uint16, group, prohibitedGroup tls.CurveID) {
		t.Helper()
		for _, address := range addresses {
			var lastError error
			probe := func(context.Context) (bool, error) {
				var state tls.ConnectionState
				state, lastError = connect(address, version, group)
				if lastError != nil {
					return false, nil
				}
				if state.CurveID != group || state.NegotiatedProtocol != "http/1.1" {
					return false, fmt.Errorf("negotiated group %v and ALPN %q", state.CurveID, state.NegotiatedProtocol)
				}
				if renewedCert != nil && !state.PeerCertificates[0].Equal(renewedCert) {
					lastError = fmt.Errorf("listener is still serving the original certificate")
					return false, nil
				}
				if prohibitedGroup != 0 {
					if _, err := connect(address, version, prohibitedGroup); err == nil {
						lastError = fmt.Errorf("listener accepted prohibited group %v", prohibitedGroup)
						return false, nil
					}
				}
				return true, nil
			}
			err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, probe)
			if err != nil {
				t.Fatalf("%s did not negotiate group %v: %v (%v)\nfirst:\n%s\nsecond:\n%s",
					address, group, err, lastError, first.output, second.output)
			}
		}
	}

	expectTLS(tls.VersionTLS13, tls.CurveP256, 0)
	for _, address := range addresses {
		if _, err := connect(address, tls.VersionTLS12, tls.CurveP256); err == nil {
			t.Fatalf("%s accepted TLS 1.2 under Modern", address)
		}
	}
	server.Spec.TLSSecurityProfile.Type = configv1.TLSProfileOldType
	if err := api.Update(ctx, server); err != nil {
		t.Fatal(err)
	}
	expectTLS(tls.VersionTLS10, tls.CurveP256, 0)

	server.Spec.TLSSecurityProfile.Type = configv1.TLSProfileIntermediateType
	if err := api.Update(ctx, server); err != nil {
		t.Fatal(err)
	}
	for _, address := range addresses {
		// Both profiles accept TLS 1.2, so wait for Intermediate to reject TLS 1.0.
		rejectsTLS10 := func(context.Context) (bool, error) {
			_, err := connect(address, tls.VersionTLS10, tls.CurveP256)
			return err != nil, nil
		}
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, rejectsTLS10); err != nil {
			t.Fatalf("%s still accepted TLS 1.0 under Intermediate", address)
		}
	}
	expectTLS(tls.VersionTLS12, tls.CurveP256, 0)

	server.Spec.TLSSecurityProfile = &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS13,
			Ciphers:       []string{"TLS_AES_128_GCM_SHA256", "TLS_AES_256_GCM_SHA384", "TLS_CHACHA20_POLY1305_SHA256"},
			Groups:        []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768},
		}},
	}
	if err := api.Update(ctx, server); err != nil {
		t.Fatal(err)
	}
	expectTLS(tls.VersionTLS13, tls.X25519MLKEM768, tls.CurveP256)

	writeServingCert(t, certDir)
	keyPair, err := tls.LoadX509KeyPair(filepath.Join(certDir, "tls.crt"), filepath.Join(certDir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	renewedCert = keyPair.Leaf
	expectTLS(tls.VersionTLS13, tls.X25519MLKEM768, tls.CurveP256)

	server.Spec.TLSAdherence = configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly
	if err := api.Update(ctx, server); err != nil {
		t.Fatal(err)
	}
	expectTLS(tls.VersionTLS12, tls.CurveP256, 0)
	server.Spec.TLSAdherence = configv1.TLSAdherencePolicy("FuturePolicy")
	if err := api.Update(ctx, server); err != nil {
		t.Fatal(err)
	}
	expectTLS(tls.VersionTLS13, tls.X25519MLKEM768, tls.CurveP256)

	if err := api.Get(ctx, leaseKey, lease); err != nil || ptr.Deref(lease.Spec.HolderIdentity, "") != leader {
		t.Fatalf("the original manager must retain the lease: %v, %v", lease.Spec.HolderIdentity, err)
	}
	assertAnonymousMetricsRejected(t, firstAddresses[1], secondAddresses[1])
}

func assertAnonymousMetricsRejected(t *testing.T, addresses ...string) {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // The suite uses a generated serving certificate.
	}}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	for _, address := range addresses {
		resp, err := httpClient.Get("https://" + address + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("anonymous metrics on %s returned HTTP %d", address, resp.StatusCode)
		}
	}
}
