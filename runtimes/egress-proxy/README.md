# The egress proxy

`ghcr.io/agentarchdev/agentarch/egress-proxy` is the only internet path a run
pod has. The platform promises a coding run reaches the model gateway, the OTel
Collector, DNS and GitHub; a Kubernetes NetworkPolicy can name a CIDR but not a
hostname, so the proxy is where the host list is enforced.

The proxy:

- accepts HTTP CONNECT and tunnels the bytes without terminating TLS, so a
  repository token or a request body never reaches it in the clear;
- forwards plain HTTP for completeness;
- matches the requested host exactly against an allow-list (`evilgithub.com`,
  `github.com.evil.net` and `sub.github.com` do not match `github.com`);
- allows CONNECT only on 443 and plain HTTP only on 80;
- refuses any other request with a 403 whose body names the host and the
  reason, so the run log says why rather than "connection refused";
- refuses to start with an empty allow-list, so a deployment that forgot its
  ConfigMap fails closed.

## Configuration

| Variable | Meaning | Default |
| --- | --- | --- |
| `EGRESS_PROXY_LISTEN` | Listen address | `:8080` |
| `EGRESS_PROXY_HOSTS_FILE` | Allow-list file, one host per line, `#` comments and blanks ignored | `/etc/agentarch-egress-proxy/hosts.txt` |
| `EGRESS_PROXY_HOSTS` | Comma-separated hosts added to the file's list | empty |

The chart renders the host list from `egressProxy.hosts` in
`deploy/values.yaml` into the `agentarch-egress-proxy` ConfigMap and mounts it
read-only. `GET /healthz` is answered by the proxy itself and is not proxied.

## The default allow-list

| Host | Why the harness needs it |
| --- | --- |
| `github.com` | `git clone` and `git push` over HTTPS |
| `api.github.com` | opening and reusing the draft pull request |
| `codeload.github.com` | the archive endpoint Git redirects to |
| `objects.githubusercontent.com` | release and repository objects GitHub serves |
| `proxy.golang.org` | a change that adds a Go dependency, per `runtimes/coding/README.md` |
| `sum.golang.org` | the checksum database for that download |

The model gateway and the Collector are cluster Services. The run pod reaches
them directly, and `NO_PROXY` names them, so they are not on this list and the
proxy never sees their traffic.

A workspace that configures a remote MCP server needs that server's host added
to `egressProxy.hosts` at install time; the proxy does not learn per-workspace
hosts at run time.

## Build and publish

```sh
docker build -f runtimes/egress-proxy/Dockerfile -t egress-proxy .
```

Publishing is `.github/workflows/egress-proxy-image.yml`, triggered by an
`egress-proxy-v*` tag (never a merge). It pushes a
`linux/amd64,linux/arm64` index to
`ghcr.io/agentarchdev/agentarch/egress-proxy:<version>`, asserts that both
manifests are present, prints the digest, and signs it with cosign keyless when
the workflow's OIDC identity can. The chart names the image by **digest**, never
by tag.

## Limits

- The proxy opens the tunnel and copies bytes, so it cannot inspect or log a
  URL or a response. That is the point (no TLS interception), but it also means
  it cannot enforce a path or a method allow-list. GitHub remains a broad
  destination by design.
- A plain HTTP request is forwarded in the clear. Nothing in the harness uses
  one; HTTPS is the path.
- The proxy is a shared Deployment. Two replicas keep a rolling update from
  breaking in-flight runs, but an outage of the whole Deployment breaks every
  run's internet path. The NetworkPolicy still keeps the run pod from reaching
  the internet directly.
