package cliproxyapi

import (
	"fmt"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	apiextensions "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	apps "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	core "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	meta "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// Deployer makes a declared workload real: the object around the pod, and with it the guarantee the
// object gives. The workload describes itself the same way either way (one pod, its replicas, its
// selector), so which deployer is used is the deployment's decision, not the workload's.
//
//	DeploymentDeployer  a Deployment. Recreate stops the old pod first, so a candidate that cannot
//	                    start is an outage until it is fixed.
//	RolloutDeployer     an Argo Rollout. The previous ReplicaSet keeps serving while the new one is
//	                    proven, and a candidate that never becomes ready is never promoted. It needs
//	                    Argo Rollouts' CRDs installed in the cluster.
//
// The Service that clients reach is not a deployer's concern: the caller owns it, under the workload's
// own name, whichever deployer is used. A deployer adds only what its mechanism needs beside it.
type Deployer interface {
	// Deploy creates the workload from the description, and returns the object whose status says
	// whether it is healthy.
	Deploy(ctx *pulumi.Context, name string, spec apps.DeploymentSpecArgs, namespace pulumi.StringInput,
		labels pulumi.StringMap, opts ...pulumi.ResourceOption) (pulumi.Resource, error)
	// Name is what the deployer calls itself, for the stack that chooses one.
	Name() string
}

// DeploymentDeployer is the plain Kubernetes Deployment: Recreate, one pod, no overlap.
type DeploymentDeployer struct{}

func (DeploymentDeployer) Name() string { return "deployment" }

func (DeploymentDeployer) Deploy(ctx *pulumi.Context, name string, spec apps.DeploymentSpecArgs,
	namespace pulumi.StringInput, labels pulumi.StringMap, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	// Recreate, not RollingUpdate.
	//
	// There is one auth directory and one refresh loop. Two pods would refresh the same tokens against
	// the same accounts at once, and rotation hands each of them a new refresh token, so one pod spends
	// the next version and the other is left holding one that was superseded. The gateway is
	// unavailable for the few seconds a Go binary takes to start, which is the right price for not
	// corrupting a credential.
	spec.Strategy = apps.DeploymentStrategyArgs{Type: pulumi.StringPtr("Recreate")}
	return apps.NewDeployment(ctx, name, &apps.DeploymentArgs{
		Metadata: meta.ObjectMetaArgs{
			Name:      pulumi.StringPtr(name),
			Namespace: namespace,
			Labels:    labels,
			// skipAwait, because the pod cannot be Ready until its keys exist, and the keys are
			// deliberately not in the Pulumi program. Without it Pulumi waits ten minutes for a rollout
			// that cannot happen and fails the whole update. The readiness probe is still the honest
			// answer to "is it up".
			Annotations: pulumi.StringMap{"pulumi.com/skipAwait": pulumi.String("true")},
		},
		Spec: spec,
	}, opts...)
}

// RolloutDeployer is an Argo Rollout: blue/green. The active Service is the caller's own Service for
// the workload, named by ActiveService; the preview Service is created here, because only this
// mechanism needs it.
//
// Argo adds `rollouts-pod-template-hash` to both selectors on every promotion. Pulumi applies them
// server-side and owns only the keys it declares, so the two writers do not fight over the same field.
type RolloutDeployer struct {
	ActiveService  string
	PreviewService string
	// Port is the container port both Services forward to.
	Port int
}

func (RolloutDeployer) Name() string { return "argo" }

func (d RolloutDeployer) Deploy(ctx *pulumi.Context, name string, spec apps.DeploymentSpecArgs,
	namespace pulumi.StringInput, labels pulumi.StringMap, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	if d.ActiveService == "" || d.PreviewService == "" || d.Port == 0 {
		return nil, fmt.Errorf("RolloutDeployer needs ActiveService, PreviewService and Port")
	}
	preview, err := core.NewService(ctx, d.PreviewService, &core.ServiceArgs{
		Metadata: meta.ObjectMetaArgs{
			Name:      pulumi.StringPtr(d.PreviewService),
			Namespace: namespace,
		},
		Spec: core.ServiceSpecArgs{
			Selector: labels,
			Ports: core.ServicePortArray{
				core.ServicePortArgs{
					Name:       pulumi.StringPtr("http"),
					Port:       pulumi.Int(80),
					TargetPort: pulumi.Int(d.Port),
				},
			},
		},
	}, opts...)
	if err != nil {
		return nil, err
	}

	return apiextensions.NewCustomResource(ctx, name, &apiextensions.CustomResourceArgs{
		ApiVersion: pulumi.String("argoproj.io/v1alpha1"),
		Kind:       pulumi.String("Rollout"),
		Metadata: meta.ObjectMetaArgs{
			Name:      pulumi.StringPtr(name),
			Namespace: namespace,
			Labels:    labels,
		},
		OtherFields: kubernetes.UntypedArgs{
			"spec": pulumi.Map{
				"replicas": spec.Replicas,
				"selector": spec.Selector,
				"template": spec.Template,
				"strategy": pulumi.Map{
					"blueGreen": pulumi.Map{
						"activeService":  pulumi.String(d.ActiveService),
						"previewService": pulumi.String(d.PreviewService),
						// A person promotes it, so a promotion is watched rather than automatic.
						"autoPromotionEnabled": pulumi.Bool(false),
						// A preview that never becomes ready is abandoned, and the active ReplicaSet
						// keeps serving all of it.
						"progressDeadlineAbort":   pulumi.Bool(true),
						"progressDeadlineSeconds": pulumi.Int(300),
					},
				},
			},
		},
	}, append(opts, pulumi.DependsOn([]pulumi.Resource{preview}))...)
}

// NewDeployer is the stack's choice by name, for a gateway called name. "deployment" (or empty) is the
// plain Deployment; "argo" is the blue/green Rollout, with `<name>-preview` beside the active Service.
// Any other value is an error rather than a quiet default, so a typo cannot select the wrong object.
func NewDeployer(kind, name string) (Deployer, error) {
	switch kind {
	case "", "deployment":
		return DeploymentDeployer{}, nil
	case "argo":
		return RolloutDeployer{ActiveService: name, PreviewService: name + "-preview", Port: Port}, nil
	}
	return nil, fmt.Errorf("unknown deployer %q: want \"deployment\" or \"argo\"", kind)
}
