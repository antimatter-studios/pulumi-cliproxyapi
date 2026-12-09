package cliproxyapi

import (
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	apps "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	core "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	meta "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// The same description, deployed two ways: one pod, its replicas and its selector. What changes is the
// object around it, and that is what these tests assert.
type deployerMocks struct {
	mu        sync.Mutex
	resources map[string]pulumi.MockResourceArgs
}

func (m *deployerMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resources[args.TypeToken+"/"+args.Name] = args
	return args.Name, args.Inputs, nil
}

func (*deployerMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func runDeployer(t *testing.T, d Deployer) map[string]pulumi.MockResourceArgs {
	t.Helper()
	mocks := &deployerMocks{resources: map[string]pulumi.MockResourceArgs{}}
	labels := pulumi.StringMap{"app": pulumi.String("ai-gateway")}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		provider, err := kubernetes.NewProvider(ctx, "test", &kubernetes.ProviderArgs{})
		if err != nil {
			return err
		}
		spec := apps.DeploymentSpecArgs{
			Replicas: pulumi.IntPtr(1),
			Selector: meta.LabelSelectorArgs{MatchLabels: labels},
			Template: core.PodTemplateSpecArgs{
				Metadata: meta.ObjectMetaArgs{Labels: labels},
				Spec: core.PodSpecArgs{
					Containers: core.ContainerArray{
						core.ContainerArgs{
							Name:  pulumi.String("ai-gateway"),
							Image: pulumi.StringPtr(DefaultImage),
						},
					},
				},
			},
		}
		_, err = d.Deploy(ctx, "ai-gateway", spec, pulumi.String("ai-gateway"),
			labels, pulumi.Provider(provider))
		return err
	}, pulumi.WithMocks("test", "test", mocks))
	if err != nil {
		t.Fatal(err)
	}
	return mocks.resources
}

func mustDeployer(t *testing.T, kind, name string) Deployer {
	t.Helper()
	d, err := NewDeployer(kind, name)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDeploymentDeployerIsThePlainDeployment(t *testing.T) {
	resources := runDeployer(t, DeploymentDeployer{})

	deployment, ok := resources["kubernetes:apps/v1:Deployment/ai-gateway"]
	if !ok {
		t.Fatalf("no Deployment; recorded: %v", namesOf(resources))
	}
	spec := at(t, object(deployment.Inputs), "spec")
	if got := text(t, spec, "strategy", "type"); got != "Recreate" {
		t.Errorf("strategy = %q, want Recreate: two pods refresh one token at once", got)
	}
	if got := text(t, object(deployment.Inputs), "metadata", "annotations", "pulumi.com/skipAwait"); got != "true" {
		t.Errorf("skipAwait = %q, want true: the pod is not Ready until its keys exist", got)
	}
	if _, ok := resources["kubernetes:argoproj.io/v1alpha1:Rollout/ai-gateway"]; ok {
		t.Error("the Deployment deployer also made a Rollout")
	}
}

func TestRolloutDeployerIsBlueGreenWithAPreviewService(t *testing.T) {
	resources := runDeployer(t, mustDeployer(t, "argo", "ai-gateway"))

	rollout, ok := resources["kubernetes:argoproj.io/v1alpha1:Rollout/ai-gateway"]
	if !ok {
		t.Fatalf("no Rollout; recorded: %v", namesOf(resources))
	}
	spec := at(t, object(rollout.Inputs), "spec")
	strategy := at(t, spec, "strategy", "blueGreen")
	if got := text(t, strategy, "activeService"); got != "ai-gateway" {
		t.Errorf("activeService = %q, want ai-gateway", got)
	}
	if got := text(t, strategy, "previewService"); got != "ai-gateway-preview" {
		t.Errorf("previewService = %q, want ai-gateway-preview", got)
	}
	if got := at(t, strategy, "progressDeadlineAbort"); !got.IsBool() || !got.BoolValue() {
		t.Errorf("progressDeadlineAbort = %v, want true: a preview that never becomes ready must be abandoned", got)
	}
	if got := at(t, strategy, "autoPromotionEnabled"); !got.IsBool() || got.BoolValue() {
		t.Error("autoPromotionEnabled is true: a promotion should be watched, not automatic")
	}
	if got := number(t, spec, "replicas"); got != 1 {
		t.Errorf("replicas = %v, want 1", got)
	}

	preview, ok := resources["kubernetes:core/v1:Service/ai-gateway-preview"]
	if !ok {
		t.Fatalf("no preview Service; recorded: %v", namesOf(resources))
	}
	port := at(t, object(preview.Inputs), "spec", "ports").ArrayValue()[0]
	if got := number(t, port, "targetPort"); got != Port {
		t.Errorf("preview targetPort = %v, want %d", got, Port)
	}
	// The active Service is the gateway's own; a deployer that also declared it would collide with it.
	if _, ok := resources["kubernetes:core/v1:Service/ai-gateway"]; ok {
		t.Error("the Rollout deployer declared the active Service, which the gateway already owns")
	}
	if _, ok := resources["kubernetes:apps/v1:Deployment/ai-gateway"]; ok {
		t.Error("the Rollout deployer also made a Deployment")
	}
}

// The whole gateway with the Argo deployer: one active Service, the preview beside it, and a Rollout
// instead of a Deployment. Before this module the deployer and the gateway both declared the active
// Service, so choosing "argo" failed the update on a duplicate resource.
func TestGatewayWithTheRolloutDeployerDeclaresEachServiceOnce(t *testing.T) {
	mocks := runAiGateway(t, Args{Hostname: "ai.example.lan", Deployer: mustDeployer(t, "argo", "ai-gateway")})

	var services []string
	for key := range mocks.resources {
		if strings.HasPrefix(key, "kubernetes:core/v1:Service/") {
			services = append(services, strings.TrimPrefix(key, "kubernetes:core/v1:Service/"))
		}
	}
	sort.Strings(services)
	if want := []string{"ai-gateway", "ai-gateway-preview"}; !sameStrings(services, want) {
		t.Errorf("services = %v, want %v", services, want)
	}
	if _, ok := mocks.resources["kubernetes:argoproj.io/v1alpha1:Rollout/ai-gateway"]; !ok {
		t.Errorf("no Rollout; recorded: %v", keysOf(mocks.resources))
	}
	if _, ok := mocks.resources["kubernetes:apps/v1:Deployment/ai-gateway"]; ok {
		t.Error("the gateway made a Deployment as well as the Rollout")
	}
}

func TestTheDeploymentIsTheDefaultAndATypoIsAnError(t *testing.T) {
	for _, kind := range []string{"", "deployment"} {
		if got := mustDeployer(t, kind, "x"); got.Name() != "deployment" {
			t.Errorf("NewDeployer(%q) = %q, want deployment", kind, got.Name())
		}
	}
	if got := mustDeployer(t, "argo", "x"); got.Name() != "argo" {
		t.Errorf("NewDeployer(argo) = %q", got.Name())
	}
	if _, err := NewDeployer("argo-rollouts", "x"); err == nil {
		t.Error("an unknown deployer name was accepted: a typo would quietly choose an object")
	}
}

func TestDefaultNamesAreTheSoftwaresName(t *testing.T) {
	mocks := &cliProxyApiMocks{resources: map[string]pulumi.MockResourceArgs{}}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := New(ctx, Args{Hostname: "ai.example.lan"})
		return err
	}, pulumi.WithMocks("test", "test", mocks))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"kubernetes:core/v1:Namespace/cli-proxy-api",
		"kubernetes:core/v1:PersistentVolumeClaim/cli-proxy-api-data",
		"kubernetes:apps/v1:Deployment/cli-proxy-api",
		"kubernetes:apps/v1:Deployment/cli-proxy-api-smoke",
		"kubernetes:core/v1:Service/cli-proxy-api",
		"kubernetes:networking.k8s.io/v1:Ingress/cli-proxy-api",
	} {
		if _, ok := mocks.resources[key]; !ok {
			t.Errorf("no %s; recorded: %v", key, keysOf(mocks.resources))
		}
	}
	pod := at(t, object(mocks.resources["kubernetes:apps/v1:Deployment/cli-proxy-api"].Inputs), "spec", "template", "spec")
	if got := text(t, volumeNamed(t, pod, "config"), "secret", "secretName"); got != "cli-proxy-api-config" {
		t.Errorf("config Secret = %q, want cli-proxy-api-config", got)
	}
}

func TestHostnameIsRequired(t *testing.T) {
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := New(ctx, Args{})
		return err
	}, pulumi.WithMocks("test", "test", &deployerMocks{resources: map[string]pulumi.MockResourceArgs{}}))
	if err == nil {
		t.Error("a gateway with no hostname was declared")
	}
}

func volumeNamed(t *testing.T, pod resource.PropertyValue, name string) resource.PropertyValue {
	t.Helper()
	for _, volume := range array(t, pod, "volumes") {
		if text(t, volume, "name") == name {
			return volume
		}
	}
	t.Fatalf("no volume %q", name)
	return resource.PropertyValue{}
}

func namesOf(m map[string]pulumi.MockResourceArgs) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	return out
}
