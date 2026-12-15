# Pull-delivery fixtures

`pull_request_review.submitted.json`, `pull_request_review.dismissed.json` and
`pull_request.closed.json` are synthetic, redacted GitHub-shaped payloads used
by the pull webhook tests. They are not recorded live GitHub deliveries.

U2 was settled on 2026-12-14: a live host control plane verified real
GitHub-signed `ping`, `installation`, and unlinked closed draft `pull_request`
deliveries with the cluster secret, and the coding App has `issues: read` and
is subscribed to both `pull_request` and `pull_request_review`. No live
linked-run rejection or `pull_request_review` delivery has been captured, so
these fixtures stay explicitly synthetic; replace them with sanitized recorded
deliveries when such captures exist.
