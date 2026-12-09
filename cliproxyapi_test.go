package cliproxyapi

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// The gateway's object graph, rather than the gateway.
//
// What this can prove is the shape each decision was made for: one replica, the config mounted as a
// single file so that mounting it cannot hide the binary, the health route that answers without a key,
// `skipAwait` — the difference between a deploy that succeeds and one that fails waiting ten minutes
// for a pod that cannot be Ready before its keys exist — and, the one that matters most, that stage one
// has no public hostname, because naming it would publish a gateway with no keys and no accounts on the
// run that first starts it.
//
// What it cannot prove is that the image answers, that `/healthz` is unauthenticated, or that a
// sign-in completes. Those are the deploy, one request to the Ingress, and the first sign-in, and no
// mock stands in for any of them.

type cliProxyApiMocks struct {
	mu        sync.Mutex
	resources map[string]pulumi.MockResourceArgs
}

func (m *cliProxyApiMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	// Keyed by type as well as name: the Deployment, the Service and the Ingress are all called
	// `ai-gateway`, which is the point of the naming and a collision for a map keyed by name alone.
	m.resources[args.TypeToken+"/"+args.Name] = args
	m.mu.Unlock()
	return args.Name, args.Inputs, nil
}

func (*cliProxyApiMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

// of returns the one recorded resource whose type ends with kind.
func (m *cliProxyApiMocks) of(t *testing.T, kind string) pulumi.MockResourceArgs {
	t.Helper()
	var found []pulumi.MockResourceArgs
	var keys []string
	for key, args := range m.resources {
		keys = append(keys, key)
		// The smoke pod is a second Deployment and is looked up by its own key: `of` is the
		// gateway's own resource.
		if strings.HasSuffix(args.TypeToken, ":"+kind) && args.Name != "ai-gateway-smoke" {
			found = append(found, args)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d %s resources, want one; recorded: %s", len(found), kind, strings.Join(keys, ", "))
	}
	return found[0]
}

func runAiGateway(t *testing.T, args Args) *cliProxyApiMocks {
	t.Helper()
	if args.Name == "" {
		// The names a running gateway already has, so these assertions read the same as the objects
		// in a cluster that adopted this module.
		args.Name = "ai-gateway"
	}
	if args.PriorityClassName == nil {
		args.PriorityClassName = pulumi.String("infra-critical")
	}
	mocks := &cliProxyApiMocks{resources: map[string]pulumi.MockResourceArgs{}}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		provider, err := kubernetes.NewProvider(ctx, "test", &kubernetes.ProviderArgs{})
		if err != nil {
			return err
		}
		_, err = New(ctx, args, pulumi.Provider(provider))
		return err
	}, pulumi.WithMocks("test", "test", mocks))
	if err != nil {
		t.Fatal(err)
	}
	return mocks
}

func TestAiGatewayKeepsOneCredentialStoreAndNoPublicName(t *testing.T) {
	mocks := runAiGateway(t, Args{Hostname: "ai.example.lan"})

	deployment := mocks.of(t, "Deployment")
	if got := text(t, object(deployment.Inputs), "metadata", "annotations", "pulumi.com/skipAwait"); got != "true" {
		t.Errorf("skipAwait = %q, want true: without it the update waits ten minutes for a pod that cannot be Ready yet and fails", got)
	}
	spec := at(t, object(deployment.Inputs), "spec")
	if got := number(t, spec, "replicas"); got != 1 {
		t.Errorf("replicas = %v, want 1: a second pod races the first's token rotation", got)
	}
	if got := text(t, spec, "strategy", "type"); got != "Recreate" {
		t.Errorf("strategy = %q, want Recreate: a rolling update briefly runs two writers on one auth dir", got)
	}

	pod := at(t, spec, "template", "spec")
	if got := at(t, pod, "automountServiceAccountToken"); !got.IsBool() || got.BoolValue() {
		t.Errorf("automountServiceAccountToken = %v, want false", got)
	}
	if got := text(t, pod, "priorityClassName"); got != "infra-critical" {
		t.Errorf("priorityClassName = %q, want infra-critical", got)
	}

	containers := at(t, pod, "containers").ArrayValue()
	if len(containers) != 1 {
		t.Fatalf("%d containers, want one", len(containers))
	}
	container := object(containers[0].ObjectValue())
	if got := text(t, container, "image"); got != "eceasy/cli-proxy-api:v8.1.17" {
		t.Errorf("image = %q, want the pinned tag", got)
	}
	if got := text(t, container, "readinessProbe", "httpGet", "path"); got != "/healthz" {
		t.Errorf("readiness probe path = %q, want /healthz: /v1/models is behind the gateway key", got)
	}

	// The gateway writes its own config, so the container does not mount the Secret: it reads the copy
	// on the claim. Mounting the Secret here would make every panel save fail again.
	var mounts []string
	for _, mount := range at(t, container, "volumeMounts").ArrayValue() {
		path := text(t, object(mount.ObjectValue()), "mountPath")
		mounts = append(mounts, path)
		if path == "/CLIProxyAPI/config.yaml" || path == baseMount {
			t.Errorf("the gateway container mounts %s, which is read-only", path)
		}
	}
	if !slices.Contains(mounts, "/root/.cli-proxy-api") {
		t.Errorf("no data claim mount; mounts are %v", mounts)
	}

	volumes := map[string]resource.PropertyValue{}
	for _, volume := range at(t, pod, "volumes").ArrayValue() {
		v := object(volume.ObjectValue())
		volumes[text(t, v, "name")] = v
	}
	if got := text(t, volumes["config"], "secret", "secretName"); got != "ai-gateway-config" {
		t.Errorf("config volume reads %q, want ai-gateway-config", got)
	}
	if got := text(t, volumes["data"], "persistentVolumeClaim", "claimName"); got != "ai-gateway-data" {
		t.Errorf("data volume claims %q, want ai-gateway-data", got)
	}

	claim := mocks.of(t, "PersistentVolumeClaim")
	if got := text(t, object(claim.Inputs), "spec", "resources", "requests", "storage"); got != "1Gi" {
		t.Errorf("claim requests %q, want 1Gi", got)
	}
	if got := text(t, object(claim.Inputs), "metadata", "annotations", "pulumi.com/skipAwait"); got != "true" {
		t.Errorf("skipAwait = %q, want true: the wait never ends when the claim is already Bound", got)
	}

	ingress := mocks.of(t, "Ingress")
	spec = at(t, object(ingress.Inputs), "spec")
	// The whole point of stage one: one name, on the LAN, and nothing that resolves publicly.
	hosts := hostsOf(t, spec)
	if want := []string{"ai.example.lan"}; !sameStrings(hosts, want) {
		t.Errorf("hosts = %v, want %v: a public name publishes a gateway with no keys yet", hosts, want)
	}
	if paths := pathsOf(t, spec); !sameStrings(paths, []string{"/"}) {
		t.Errorf("paths = %v, want the catch-all: the LAN name serves the panel too", paths)
	}
	if _, ok := at(t, spec).ObjectValue()["tls"]; ok {
		t.Error("the Ingress has tls: TLS terminates in front of the cluster")
	}

	for _, kind := range []string{"Deployment", "Service", "Ingress", "PersistentVolumeClaim"} {
		inputs := object(mocks.of(t, kind).Inputs)
		if got := text(t, inputs, "metadata", "namespace"); got != "ai-gateway" {
			t.Errorf("%s namespace = %q, want ai-gateway", kind, got)
		}
	}
}

func TestAiGatewayAddsThePublicNameOnlyWhenAsked(t *testing.T) {
	mocks := runAiGateway(t, Args{Hostname: "ai.example.lan", PublicHostname: "ai.example.com"})

	ingresses := map[string]pulumi.MockResourceArgs{}
	for _, args := range mocks.all("Ingress") {
		ingresses[args.Name] = args
	}
	if len(ingresses) != 2 {
		t.Fatalf("%d Ingresses, want two: the LAN name and the public one", len(ingresses))
	}

	lan := at(t, object(ingresses["ai-gateway"].Inputs), "spec")
	if got := hostsOf(t, lan); !sameStrings(got, []string{"ai.example.lan"}) {
		t.Errorf("LAN hosts = %v, want only ai.example.lan", got)
	}
	if got := pathsOf(t, lan); !sameStrings(got, []string{"/"}) {
		t.Errorf("LAN paths = %v, want the catch-all: the panel answers on the LAN name", got)
	}

	// The public name answers inference, health and the panel.
	//
	// The panel is how the gateway is administered from anywhere, and `management.secret-key` is
	// what protects it — `management.allow-remote: true` is why it answers beyond the pod's own
	// loopback at all. A catch-all would also publish whatever the gateway adds next.
	public := at(t, object(ingresses["ai-gateway-public"].Inputs), "spec")
	if got := hostsOf(t, public); !sameStrings(got, []string{"ai.example.com"}) {
		t.Errorf("public hosts = %v, want only the public name", got)
	}
	paths := pathsOf(t, public)
	if !sameStrings(paths, DefaultPublicPaths) {
		t.Fatalf("public paths = %v, want %v", paths, DefaultPublicPaths)
	}
	for _, path := range []string{"/management.html", "/v0/management"} {
		if !contains(paths, path) {
			t.Errorf("public paths = %v, want %q: the panel must be reachable", paths, path)
		}
	}
	if contains(paths, "/") {
		t.Error(`public paths include "/": the public name must list its routes rather than catch every path`)
	}
}

// contains reports whether values includes want.
func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// all returns every recorded resource whose type ends with kind.
func (m *cliProxyApiMocks) all(kind string) []pulumi.MockResourceArgs {
	var found []pulumi.MockResourceArgs
	for _, args := range m.resources {
		// The smoke pod is a second Deployment and is looked up by its own key: `of` is the
		// gateway's own resource.
		if strings.HasSuffix(args.TypeToken, ":"+kind) && args.Name != "ai-gateway-smoke" {
			found = append(found, args)
		}
	}
	return found
}

// pathsOf returns the path of every rule in one Ingress.
func pathsOf(t *testing.T, spec resource.PropertyValue) []string {
	t.Helper()
	var paths []string
	for _, rule := range at(t, spec, "rules").ArrayValue() {
		for _, path := range at(t, object(rule.ObjectValue()), "http", "paths").ArrayValue() {
			paths = append(paths, text(t, object(path.ObjectValue()), "path"))
		}
	}
	return paths
}

func hostsOf(t *testing.T, spec resource.PropertyValue) []string {
	t.Helper()
	var hosts []string
	for _, rule := range at(t, spec, "rules").ArrayValue() {
		hosts = append(hosts, text(t, object(rule.ObjectValue()), "host"))
	}
	return hosts
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// object returns the inputs of a resource as a property value, so every helper below takes one shape.
func object(m resource.PropertyMap) resource.PropertyValue {
	return resource.NewObjectProperty(m)
}

// at walks object-valued properties by name.
func at(t *testing.T, v resource.PropertyValue, path ...string) resource.PropertyValue {
	t.Helper()
	for _, key := range path {
		if !v.IsObject() {
			t.Fatalf("%s is %v, not an object", key, v)
		}
		v = v.ObjectValue()[resource.PropertyKey(key)]
	}
	return v
}

func text(t *testing.T, v resource.PropertyValue, path ...string) string {
	t.Helper()
	got := at(t, v, path...)
	if !got.IsString() {
		t.Fatalf("%s is %v, not a string", strings.Join(path, "."), got)
	}
	return got.StringValue()
}

func number(t *testing.T, v resource.PropertyValue, path ...string) float64 {
	t.Helper()
	got := at(t, v, path...)
	if !got.IsNumber() {
		t.Fatalf("%s is %v, not a number", strings.Join(path, "."), got)
	}
	return got.NumberValue()
}

// array returns the elements of an array-valued property.
func array(t *testing.T, v resource.PropertyValue, path ...string) []resource.PropertyValue {
	t.Helper()
	got := at(t, v, path...)
	if !got.IsArray() {
		t.Fatalf("%s is %v, not an array", strings.Join(path, "."), got)
	}
	return got.ArrayValue()
}

// stringsOf returns the elements of an array of strings, which is what container args are.
func stringsOf(t *testing.T, v resource.PropertyValue, path ...string) []string {
	t.Helper()
	var out []string
	for _, item := range array(t, v, path...) {
		if !item.IsString() {
			t.Fatalf("%s holds %v, not a string", strings.Join(path, "."), item)
		}
		out = append(out, item.StringValue())
	}
	return out
}

// The config lives on the claim the gateway may write to, because the panel saves by rewriting that
// file and a Secret mount is read-only. The Secret seeds it, and only a reset lets the Secret win.
func TestAiGatewaySeedsTheConfigOntoTheClaim(t *testing.T) {
	mocks := runAiGateway(t, Args{Hostname: "ai.example.lan"})
	pod := at(t, object(mocks.of(t, "Deployment").Inputs), "spec", "template", "spec")

	init := array(t, pod, "initContainers")[0]
	script := stringsOf(t, init, "args")[0]
	for _, want := range []string{"-f " + runtimeConfig, "cp " + baseConfig + " " + runtimeConfig} {
		if !strings.Contains(script, want) {
			t.Errorf("seed script does not contain %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "true = true") {
		t.Error("the seed script resets by default: a deployment would undo every panel edit")
	}

	container := array(t, pod, "containers")[0]
	// The image has only a Cmd, no ENTRYPOINT: setting args replaces it, so without an explicit
	// command the runtime execs "-config" and the pod crash-loops.
	if got := stringsOf(t, container, "command"); len(got) != 1 || got[0] != "./CLIProxyAPI" {
		t.Errorf("container command = %v, want ./CLIProxyAPI: args replace the image's Cmd", got)
	}
	if got := stringsOf(t, container, "args"); len(got) != 2 || got[0] != "-config" || got[1] != runtimeConfig {
		t.Errorf("container args = %v, want -config %s: the image's default config path is a read-only mount", got, runtimeConfig)
	}
	for _, mount := range array(t, container, "volumeMounts") {
		if text(t, mount, "mountPath") == baseMount {
			t.Error("the gateway container mounts the read-only Secret: saving in the panel would fail again")
		}
	}
}

func TestAiGatewayResetLetsTheSecretReplaceTheLiveConfig(t *testing.T) {
	mocks := runAiGateway(t, Args{Hostname: "ai.example.lan", ResetConfig: true})
	pod := at(t, object(mocks.of(t, "Deployment").Inputs), "spec", "template", "spec")
	script := stringsOf(t, array(t, pod, "initContainers")[0], "args")[0]
	if !strings.Contains(script, "true = true") {
		t.Errorf("resetConfig does not make the Secret win:\n%s", script)
	}
}

// A deploy is only allowed to touch the gateway after a pod of the same image and config has
// started with no auth directory, which is what catches an image or a config that crash-loops.
func TestAiGatewaySmokesTheImageBeforeTheGateway(t *testing.T) {
	mocks := runAiGateway(t, Args{Hostname: "ai.example.lan"})

	smoke, ok := mocks.resources["kubernetes:apps/v1:Deployment/ai-gateway-smoke"]
	if !ok {
		t.Fatalf("no smoke Deployment; recorded: %v", keysOf(mocks.resources))
	}
	spec := at(t, object(smoke.Inputs), "spec")
	pod := at(t, spec, "template", "spec")

	// No claim: the smoke pod must hold no credential, or a second pod would refresh the same
	// tokens as the gateway while both are alive.
	for _, volume := range array(t, pod, "volumes") {
		if _, has := volume.ObjectValue()["persistentVolumeClaim"]; has {
			t.Error("the smoke pod mounts a claim: it would refresh the gateway's own tokens")
		}
	}
	container := array(t, pod, "containers")[0]
	if got := stringsOf(t, container, "args"); len(got) != 2 || got[1] != "/config/config.yaml" {
		t.Errorf("smoke args = %v, want the config it is given", got)
	}
	if got := text(t, container, "readinessProbe", "httpGet", "path"); got != "/healthz" {
		t.Errorf("smoke readiness at %q, want /healthz: that is the check the deploy waits on", got)
	}

}

func keysOf(m map[string]pulumi.MockResourceArgs) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
