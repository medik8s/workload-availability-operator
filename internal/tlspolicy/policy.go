package tlspolicy

import (
	"context"
	"crypto/tls"
	"fmt"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configv1 "github.com/openshift/api/config/v1"
	openshifttls "github.com/openshift/controller-runtime-common/pkg/tls"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
)

// +kubebuilder:rbac:groups=config.openshift.io,resources=apiservers,verbs=get;list;watch

// Policy shares an immutable policy snapshot across both HTTPS listeners.
type Policy struct {
	current atomic.Pointer[tls.Config]
}

// Load reads the initial policy. A missing API is expected on plain Kubernetes.
func Load(ctx context.Context, reader client.Reader) (*Policy, error) {
	p := &Policy{}
	if err := p.refresh(ctx, reader); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return p, nil
}

func (p *Policy) refresh(ctx context.Context, reader client.Reader) error {
	server := &configv1.APIServer{}
	if err := reader.Get(ctx, client.ObjectKey{Name: openshifttls.APIServerName}, server); err != nil {
		return fmt.Errorf("read central TLS policy: %w", err)
	}
	if !libgocrypto.ShouldHonorClusterTLSProfile(server.Spec.TLSAdherence) {
		p.current.Store(nil)
		return nil
	}

	profile := server.Spec.TLSSecurityProfile
	if profile != nil && profile.Type != "" && profile.Type != configv1.TLSProfileCustomType {
		if _, ok := configv1.TLSProfiles[profile.Type]; !ok {
			return fmt.Errorf("unknown central TLS profile %q", profile.Type)
		}
	}
	spec, err := openshifttls.GetTLSProfileSpec(profile)
	if err != nil {
		return err
	}
	if _, err := libgocrypto.TLSVersion(string(spec.MinTLSVersion)); err != nil {
		return err
	}
	apply, unsupported := openshifttls.NewTLSConfigFromProfile(spec)
	settings := &tls.Config{}
	apply(settings)
	if (settings.MinVersion < tls.VersionTLS13 && len(settings.CipherSuites) == 0) ||
		(len(spec.Groups) > 0 && len(settings.CurvePreferences) == 0) {
		return fmt.Errorf("central TLS profile has no usable ciphers or groups: %v", unsupported)
	}
	if len(unsupported) > 0 {
		ctrl.Log.WithName("tls-policy").Info("Ignoring settings unsupported by Go TLS", "settings", unsupported)
	}
	p.current.Store(settings)
	return nil
}

// Configure installs the handshake callback before controller-runtime starts the listener.
// Clone the live server config so certificate rotation and protocol options still apply.
func (p *Policy) Configure(base *tls.Config) {
	base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		settings := p.current.Load()
		if settings == nil {
			return nil, nil
		}
		config := base.Clone()
		config.MinVersion = settings.MinVersion
		config.CipherSuites = settings.CipherSuites
		config.CurvePreferences = settings.CurvePreferences
		config.SessionTicketsDisabled = true
		return config, nil
	}
}

// Watch observes changes on every replica, including replicas that do not lead.
func (p *Policy) Watch(mgr ctrl.Manager) error {
	needLeaderElection := false
	return ctrl.NewControllerManagedBy(mgr).
		Named("central-tls-policy").
		For(&configv1.APIServer{}).
		WithOptions(controller.Options{NeedLeaderElection: &needLeaderElection}).
		Complete(reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
			if req.Name != openshifttls.APIServerName {
				return ctrl.Result{}, nil
			}
			// Keep the last valid snapshot on errors and let the controller retry.
			return ctrl.Result{}, p.refresh(ctx, mgr.GetAPIReader())
		}))
}
