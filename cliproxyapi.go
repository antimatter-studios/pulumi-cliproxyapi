// Package cliproxyapi deploys CLIProxyAPI (https://github.com/router-for-me/CLIProxyAPI) to Kubernetes
// with Pulumi: one endpoint and one set of client keys in front of the subscription accounts a person
// already pays for (Claude, Codex, Gemini and anything OpenAI- or Anthropic-compatible), served back as
// OpenAI-, Claude- and Gemini-compatible APIs.
//
// Everything about it lives in one namespace: the token files, the refresh loop and the key material
// are in one volume, used by one pod. The credential is not in the Pulumi program: the config, with the
// client keys and the management key, is a Secret created outside it, because a Pulumi-declared Secret
// puts its value in stack state.
package cliproxyapi

import (
	"fmt"
	"strconv"
	"strings"

	apps "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	core "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	meta "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	networking "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/networking/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

const (
	// DefaultName names the namespace and every object in it.
	DefaultName = "cli-proxy-api"
	// DefaultImage is pinned rather than `latest`, which the project's own compose file uses: a
	// release that changes the config layout between runs changes whether every client can reach a
	// model, and the layout has already moved once (`config-version: 8`). The tag moves deliberately,
	// with the config file.
	DefaultImage = "eceasy/cli-proxy-api:v8.1.17"
	// Port is the port the gateway listens on in the container.
	Port = 8317
)

// The config the gateway reads, on the claim it can write to, and the Secret's copy it is seeded from.
const (
	authDir       = "/root/.cli-proxy-api"
	runtimeConfig = authDir + "/config.yaml"
	baseMount     = "/etc/cli-proxy-api"
	baseConfig    = baseMount + "/config.yaml"
)

// DefaultPublicPaths are the routes the public name answers on: inference, health and the panel.
//
// `/v1` carries the OpenAI- and Anthropic-compatible routes, `/v1beta` is Gemini, `/openai` the video
// routes, `/backend-api` Codex's alias of its own backend, and `/healthz` the health route.
// `/management.html` is the panel and `/v0/management` its API; `/v8/management` is the same API in its
// v8 shape, and the panel probes it first. `management.secret-key` is the barrier for those, not the
// network. `/` stays out, so a route the gateway adds later is not published without being named here.
var DefaultPublicPaths = []string{"/v1", "/v1beta", "/openai", "/backend-api", "/healthz", "/management.html", "/v0/management", "/v8/management"}

// Args describe one gateway.
type Args struct {
	// Name names the namespace, the workload, its Service, claim and Ingresses, and the container.
	// Empty is DefaultName.
	Name string
	// Image is the gateway image. Empty is DefaultImage.
	Image string
	// Hostname is the name it answers on for every path, normally a LAN name. Required.
	Hostname string
	// PublicHostname, when set, is a second Ingress that answers only PublicPaths.
	PublicHostname string
	// PublicPaths are the routes PublicHostname answers. Empty is DefaultPublicPaths.
	PublicPaths []string
	// ConfigSecret is the Secret, in the gateway's namespace, holding `config.yaml`. It is created
	// outside the program. Empty is `<Name>-config`.
	ConfigSecret string
	// ResetConfig replaces the config the gateway has been editing with the Secret's copy.
	//
	// The gateway owns its config at runtime: the panel writes models, aliases and upstreams, and those
	// edits are the live configuration. A deployment must not quietly undo them, so the Secret's copy is
	// only a starting point, unless someone asks for it to win again: set this, deploy, then unset it.
	ResetConfig bool
	// PriorityClassName for the gateway's pod. Optional.
	PriorityClassName pulumi.StringInput
	// Deployer decides the object around the pod. Nil is DeploymentDeployer.
	Deployer Deployer
}

// CliProxyApi is what New created.
type CliProxyApi struct {
	Namespace *core.Namespace
	Data      *core.PersistentVolumeClaim
	// Smoke runs the candidate image and config with no auth directory, and must be Ready before the
	// gateway's own workload is touched.
	Smoke *apps.Deployment
	// Workload is the Deployer's object.
	Workload pulumi.Resource
	Service  *core.Service
	Ingress  *networking.Ingress
	// PublicIngress is nil without a PublicHostname.
	PublicIngress *networking.Ingress
}

// seedScript copies the Secret's config onto the claim when there is none, or when a reset was asked
// for. Once the gateway has been edited, the claim's copy is the live one: overwriting it on every
// deploy would undo a model or an upstream somebody added in the panel, and nothing would say why.
func seedScript(name string, reset bool) string {
	return strings.Join([]string{
		"set -eu",
		"if [ " + strconv.FormatBool(reset) + " = true ]; then",
		"  echo '" + name + ": resetConfig is set, so the Secret replaces the live config'",
		"elif [ -f " + runtimeConfig + " ]; then",
		"  echo '" + name + ": keeping the live config on the claim'",
		"  exit 0",
		"fi",
		"cp " + baseConfig + " " + runtimeConfig,
		"echo '" + name + ": seeded the config from the Secret'",
	}, "\n")
}

// New declares the gateway. opts apply to every resource, so a Kubernetes provider goes there.
//
// The resources are declared at the top level of the stack rather than under a component, under the
// names of the objects they create, so a stack that already runs a gateway under these names adopts
// this without replacing anything.
func New(ctx *pulumi.Context, args Args, opts ...pulumi.ResourceOption) (*CliProxyApi, error) {
	if args.Hostname == "" {
		return nil, fmt.Errorf("cliproxyapi: Hostname is required")
	}
	name := args.Name
	if name == "" {
		name = DefaultName
	}
	image := args.Image
	if image == "" {
		image = DefaultImage
	}
	publicPaths := args.PublicPaths
	if len(publicPaths) == 0 {
		publicPaths = DefaultPublicPaths
	}
	configSecret := args.ConfigSecret
	if configSecret == "" {
		configSecret = name + "-config"
	}
	deployer := args.Deployer
	if deployer == nil {
		deployer = DeploymentDeployer{}
	}
	after := func(deps ...pulumi.Resource) []pulumi.ResourceOption {
		return append(append([]pulumi.ResourceOption{}, opts...), pulumi.DependsOn(deps))
	}

	out := &CliProxyApi{}
	var err error

	out.Namespace, err = core.NewNamespace(ctx, name, &core.NamespaceArgs{
		Metadata: meta.ObjectMetaArgs{
			Name: pulumi.StringPtr(name),
		},
	}, opts...)
	if err != nil {
		return nil, err
	}
	ns := out.Namespace.Metadata.Name().Elem()

	labels := pulumi.StringMap{
		"app": pulumi.String(name),
	}

	// The OAuth tokens, and the store that goes with them.
	//
	// A claim rather than a hostPath, because this is data the gateway owns and would have to rebuild.
	// Give the claim's storage class a Retain policy, so that deleting the claim releases the volume
	// rather than erasing the refresh tokens. Losing them is not fatal, it is a sign-in per account
	// again. The `kv.db` beside them holds cooldowns and cached thought signatures, which are derived
	// state: losing it costs a cold start and nothing else.
	out.Data, err = core.NewPersistentVolumeClaim(ctx, name+"-data", &core.PersistentVolumeClaimArgs{
		// skipAwait: Pulumi's readiness wait for a claim never ends when it adopts one that is already
		// Bound, and it times out after five minutes.
		Metadata: meta.ObjectMetaArgs{
			Name:      pulumi.StringPtr(name + "-data"),
			Namespace: ns,
			Annotations: pulumi.StringMap{
				"pulumi.com/skipAwait": pulumi.String("true"),
			},
		},
		Spec: core.PersistentVolumeClaimSpecArgs{
			AccessModes: pulumi.StringArray{
				pulumi.String("ReadWriteOnce"),
			},
			Resources: core.VolumeResourceRequirementsArgs{
				Requests: pulumi.StringMap{
					"storage": pulumi.String("1Gi"),
				},
			},
		},
	}, after(out.Namespace)...)
	if err != nil {
		return nil, err
	}

	// The smoke pod is the deploy's own check, and the reason a candidate cannot take the gateway down
	// with it: it runs the candidate image and the config with no auth directory, and Pulumi waits for
	// it to be Ready. A pod that cannot start fails the update here, before the gateway's own workload
	// is touched.
	//
	// No claim, so it holds no credential: the config's auth directory is empty in this pod, and a
	// second pod refreshing the same tokens is the thing that must not happen by accident.
	smokeLabels := pulumi.StringMap{"app": pulumi.String(name + "-smoke")}
	out.Smoke, err = apps.NewDeployment(ctx, name+"-smoke", &apps.DeploymentArgs{
		Metadata: meta.ObjectMetaArgs{
			Name:      pulumi.StringPtr(name + "-smoke"),
			Namespace: ns,
			Labels:    smokeLabels,
		},
		Spec: apps.DeploymentSpecArgs{
			Replicas: pulumi.IntPtr(1),
			Selector: meta.LabelSelectorArgs{MatchLabels: smokeLabels},
			Strategy: apps.DeploymentStrategyArgs{Type: pulumi.StringPtr("Recreate")},
			Template: core.PodTemplateSpecArgs{
				Metadata: meta.ObjectMetaArgs{Labels: smokeLabels},
				Spec: core.PodSpecArgs{
					AutomountServiceAccountToken: pulumi.BoolPtr(false),
					Containers: core.ContainerArray{
						core.ContainerArgs{
							Name:    pulumi.String("smoke"),
							Image:   pulumi.StringPtr(image),
							Command: pulumi.StringArray{pulumi.String("./CLIProxyAPI")},
							Args: pulumi.StringArray{
								pulumi.String("-config"),
								pulumi.String("/config/config.yaml"),
							},
							ReadinessProbe: core.ProbeArgs{
								HttpGet: core.HTTPGetActionArgs{
									Path: pulumi.StringPtr("/healthz"),
									Port: pulumi.IntPtr(Port),
								},
								InitialDelaySeconds: pulumi.IntPtr(2),
								PeriodSeconds:       pulumi.IntPtr(5),
								FailureThreshold:    pulumi.IntPtr(3),
							},
							VolumeMounts: core.VolumeMountArray{
								core.VolumeMountArgs{
									Name:      pulumi.String("config"),
									MountPath: pulumi.String("/config"),
									ReadOnly:  pulumi.BoolPtr(true),
								},
							},
							Resources: core.ResourceRequirementsArgs{
								Requests: pulumi.StringMap{"cpu": pulumi.String("25m"), "memory": pulumi.String("64Mi")},
								Limits:   pulumi.StringMap{"memory": pulumi.String("256Mi")},
							},
						},
					},
					Volumes: core.VolumeArray{
						core.VolumeArgs{
							Name: pulumi.String("config"),
							Secret: core.SecretVolumeSourceArgs{
								SecretName: pulumi.StringPtr(configSecret),
							},
						},
					},
				},
			},
		},
	}, after(out.Namespace)...)
	if err != nil {
		return nil, err
	}

	// What the gateway is, not how it is rolled out: the pod, the replicas and the selector. The
	// deployer decides the object around them and the guarantee that comes with it.
	spec := apps.DeploymentSpecArgs{
		Replicas: pulumi.IntPtr(1),
		Selector: meta.LabelSelectorArgs{
			MatchLabels: labels,
		},
		Template: core.PodTemplateSpecArgs{
			Metadata: meta.ObjectMetaArgs{
				Labels: labels,
			},
			Spec: core.PodSpecArgs{
				PriorityClassName: args.PriorityClassName,
				// Nothing in this pod talks to the API server.
				AutomountServiceAccountToken: pulumi.BoolPtr(false),
				// The config is seeded once and then owned by the gateway. A Secret volume is
				// read-only, so the panel could not save; a copy on the claim can be edited and
				// survives a restart, and this is what puts the first one there.
				InitContainers: core.ContainerArray{
					core.ContainerArgs{
						Name:  pulumi.String("seed-config"),
						Image: pulumi.StringPtr(image),
						// The image is used for `cp`, not for anything it knows about the gateway:
						// pulling a second image for one copy would be worse.
						Command: pulumi.StringArray{pulumi.String("/bin/sh"), pulumi.String("-c")},
						Args:    pulumi.StringArray{pulumi.String(seedScript(name, args.ResetConfig))},
						VolumeMounts: core.VolumeMountArray{
							core.VolumeMountArgs{
								Name:      pulumi.String("data"),
								MountPath: pulumi.String(authDir),
							},
							core.VolumeMountArgs{
								Name:      pulumi.String("config"),
								MountPath: pulumi.String(baseMount),
								ReadOnly:  pulumi.BoolPtr(true),
							},
						},
					},
				},
				Containers: core.ContainerArray{
					core.ContainerArgs{
						Name:  pulumi.String(name),
						Image: pulumi.StringPtr(image),
						Ports: core.ContainerPortArray{
							core.ContainerPortArgs{
								Name:          pulumi.StringPtr("http"),
								ContainerPort: pulumi.Int(Port),
							},
						},
						// The gateway reads its config from the data claim, not from the Secret: it
						// rewrites that file when someone saves in the panel, and a Secret is mounted
						// read-only, so a save could never land.
						//
						// The image declares no ENTRYPOINT, only a Cmd of "./CLIProxyAPI". Kubernetes
						// replaces that Cmd when `args` is set, so the binary has to be named here as
						// well; otherwise the runtime tries to exec "-config" and the pod crash-loops.
						Command: pulumi.StringArray{
							pulumi.String("./CLIProxyAPI"),
						},
						Args: pulumi.StringArray{
							pulumi.String("-config"),
							pulumi.String(runtimeConfig),
						},
						VolumeMounts: core.VolumeMountArray{
							// The default auth directory is `~/.cli-proxy-api`, and this image runs as
							// root, so the token files land here without being told. The config lives
							// beside them, because this is the claim the gateway may write to.
							core.VolumeMountArgs{
								Name:      pulumi.String("data"),
								MountPath: pulumi.String(authDir),
							},
						},
						Resources: core.ResourceRequirementsArgs{
							Requests: pulumi.StringMap{
								// A Go binary holding a few streams open; no model runs here.
								"cpu":    pulumi.String("25m"),
								"memory": pulumi.String("64Mi"),
							},
							Limits: pulumi.StringMap{
								// Streaming buffers are per request, so this is headroom for
								// concurrency rather than for the process.
								"memory": pulumi.String("512Mi"),
							},
						},
						// Health from `GET /healthz`, not from `/v1/models`: the models route is
						// behind the gateway key, so a probe there would carry the credential in the
						// pod spec and read a 401 as a failure.
						ReadinessProbe: core.ProbeArgs{
							HttpGet: core.HTTPGetActionArgs{
								Path: pulumi.StringPtr("/healthz"),
								Port: pulumi.String("http"),
							},
							InitialDelaySeconds: pulumi.IntPtr(2),
							PeriodSeconds:       pulumi.IntPtr(10),
							FailureThreshold:    pulumi.IntPtr(3),
						},
					},
				},
				Volumes: core.VolumeArray{
					core.VolumeArgs{
						Name: pulumi.String("data"),
						PersistentVolumeClaim: core.PersistentVolumeClaimVolumeSourceArgs{
							ClaimName: out.Data.Metadata.Name().Elem(),
						},
					},
					core.VolumeArgs{
						Name: pulumi.String("config"),
						// Created outside the program. On a cluster rebuilt from nothing the pod stays
						// in ContainerCreating naming the missing Secret, which is the right way for an
						// absent credential to fail: loudly, and saying what is missing.
						Secret: core.SecretVolumeSourceArgs{
							SecretName: pulumi.StringPtr(configSecret),
						},
					},
				},
			},
		},
	}

	out.Workload, err = deployer.Deploy(ctx, name, spec, ns, labels, after(out.Data, out.Smoke)...)
	if err != nil {
		return nil, err
	}

	out.Service, err = core.NewService(ctx, name, &core.ServiceArgs{
		Metadata: meta.ObjectMetaArgs{
			Name:      pulumi.StringPtr(name),
			Namespace: ns,
		},
		Spec: core.ServiceSpecArgs{
			Selector: labels,
			Ports: core.ServicePortArray{
				core.ServicePortArgs{
					Name:       pulumi.StringPtr("http"),
					Port:       pulumi.Int(80),
					TargetPort: pulumi.Int(Port),
				},
			},
		},
	}, after(out.Namespace)...)
	if err != nil {
		return nil, err
	}

	ingress := func(resourceName, host string, paths []string) (*networking.Ingress, error) {
		rules := make(networking.HTTPIngressPathArray, len(paths))
		for i, path := range paths {
			rules[i] = networking.HTTPIngressPathArgs{
				Path:     pulumi.StringPtr(path),
				PathType: pulumi.String("Prefix"),
				Backend: networking.IngressBackendArgs{
					Service: networking.IngressServiceBackendArgs{
						Name: out.Service.Metadata.Name().Elem(),
						Port: networking.ServiceBackendPortArgs{
							Number: pulumi.IntPtr(80),
						},
					},
				},
			}
		}
		// No `tls`: TLS for a public name is expected to terminate in front of the cluster (a tunnel
		// or a proxy holding the certificate), and a LAN name has no certificate to hold.
		return networking.NewIngress(ctx, resourceName, &networking.IngressArgs{
			Metadata: meta.ObjectMetaArgs{
				Name:      pulumi.StringPtr(resourceName),
				Namespace: ns,
			},
			Spec: networking.IngressSpecArgs{
				IngressClassName: pulumi.StringPtr("traefik"),
				Rules: networking.IngressRuleArray{
					networking.IngressRuleArgs{
						Host: pulumi.StringPtr(host),
						Http: networking.HTTPIngressRuleValueArgs{
							Paths: rules,
						},
					},
				},
			},
		}, after(out.Service)...)
	}

	// The LAN name answers on everything; the public name lists its routes.
	if out.Ingress, err = ingress(name, args.Hostname, []string{"/"}); err != nil {
		return nil, err
	}
	if args.PublicHostname != "" {
		if out.PublicIngress, err = ingress(name+"-public", args.PublicHostname, publicPaths); err != nil {
			return nil, err
		}
	}
	return out, nil
}
