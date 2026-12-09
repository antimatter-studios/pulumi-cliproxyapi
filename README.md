# pulumi-cliproxyapi

[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) on Kubernetes, declared with Pulumi in Go.

CLIProxyAPI signs in to the subscription accounts you already pay for (Claude, Codex, Gemini and
anything OpenAI- or Anthropic-compatible) and serves them back as OpenAI-, Claude- and
Gemini-compatible APIs. Clients hold a gateway key, never a provider credential.

```go
import cliproxyapi "github.com/antimatter-studios/pulumi-cliproxyapi"

deployer, err := cliproxyapi.NewDeployer("deployment", "cli-proxy-api") // or "argo"
if err != nil {
	return err
}
_, err = cliproxyapi.New(ctx, cliproxyapi.Args{
	Hostname:       "ai.example.lan",
	PublicHostname: "ai.example.com", // optional: answers only DefaultPublicPaths
	Deployer:       deployer,
}, pulumi.Provider(cluster))
```

## What it declares

All in one namespace, named `Args.Name` (default `cli-proxy-api`):

| Object | Why |
|---|---|
| Namespace | Tokens, refresh loop and keys live together and nowhere else. |
| PVC `<name>-data` | The OAuth tokens and the live config. Use a storage class with a `Retain` policy. |
| Deployment `<name>-smoke` | Runs the candidate image and config with **no** auth directory. Pulumi waits for it, so an image or config that cannot start fails the update before the gateway is touched. |
| The gateway workload | One replica, from the chosen `Deployer`. An init container seeds the config onto the claim once; after that the gateway (and its panel) owns it. |
| Service `<name>` | What clients and the Ingresses reach. |
| Ingress `<name>` | `Hostname`, every path. |
| Ingress `<name>-public` | Only with `PublicHostname`, and only `PublicPaths`: inference, health and the management panel. |

The config is **not** in the program. Create the Secret `<name>-config` (key `config.yaml`) in the
namespace yourself: a Pulumi-declared Secret would put the client and management keys in stack
state. Until it exists the pod waits in `ContainerCreating`, naming it.

`ResetConfig: true` makes the Secret replace the config the gateway has been editing. Set it,
deploy, unset it.

## Deployers

| `NewDeployer(kind, …)` | Object | Guarantee |
|---|---|---|
| `"deployment"` (default) | Deployment, `Recreate` | One pod, never two refreshing the same tokens. A candidate that cannot start is an outage until fixed (the smoke pod is what catches most of those first). |
| `"argo"` | Argo Rollout, blue/green, preview Service `<name>-preview`, `autoPromotionEnabled: false`, `progressDeadlineAbort` | The old pod keeps serving until a person promotes the new one; a candidate that never becomes ready is abandoned. Needs Argo Rollouts' CRDs. |

Any other value is an error, so a typo cannot pick an object.

## Adopting an existing gateway

Resources are declared at the top level of the stack, under the names of the objects they
create, so setting `Args.Name` to the names a running gateway already has adopts it without
replacing anything. Renaming later (`Args.Name` → `cli-proxy-api`) is a migration: a new
namespace, the token volume moved to it, and an Ingress cutover.

## Development

```sh
go vet ./... && go test ./...
```

The tests assert the object graph with Pulumi mocks. They cannot prove the image answers or that a
sign-in completes.

## License

MIT
