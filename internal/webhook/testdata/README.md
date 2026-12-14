# Pull-delivery fixtures

`pull_request_review.submitted.json`, `pull_request_review.dismissed.json` and
`pull_request.closed.json` are synthetic, redacted GitHub-shaped payloads used
by the pull webhook tests. They are not recorded live GitHub deliveries.

No real signed pull delivery has been recorded in this slice. U2 (granting the
coding App `issues: read` and subscribing it to `pull_request` and
`pull_request_review`) remains open; when it is settled, replace these fixtures
with sanitized recorded deliveries or keep them explicitly labelled synthetic.
