# CI/CD

The workflows use GitHub-hosted Ubuntu runners, PR cancellation, independent main CI runs, and a release that starts on every push to main without waiting for the `CI` workflow. Untrusted contribution code must not execute on internal infrastructure runners. The optional proxy helper emits nothing when no proxy is configured; Go/runtime images and CI PostgreSQL use the public `mirror.gcr.io` mirror, and frontend compilation uses the pinned official Vite+ image from GHCR.

## Checks

- Web: `setup-vp` installs the pinned Vite+ version, uses Bun from root `packageManager` with a frozen lockfile, then runs `vp check`, Vitest, Chromium Playwright tests with synthetic API fixtures, and the production build. Browser tests exercise follow-up navigation, state actions, settings and mobile layout without contacting a real GitHub account or sending Telegram messages.
- API: Go version from `apps/api/go.mod`, `go vet`, and `go test -race ./... -count=1` against PostgreSQL 16. Every run gets a unique container and loopback port; cleanup runs on failure too. PR runs do not share uploaded Go caches.
- Container: build the single root-context `apps/api/Dockerfile` without pushing; run embedded asset and routing tests against the real web bundle.
- `workflow_dispatch` can rerun CI when needed. Main runs are not cancelled by later pushes.

## Release

Every push to main starts Release, and it can be started by hand on main. It does not wait for CI, so a commit whose checks fail is still published as long as the image builds, including the embedded asset tests in the Dockerfile. Pull requests and other branches cannot publish. Release checks out the exact pushed SHA and runs serially.

Image: `ghcr.io/yldm-ai/pr-desk`.

It receives `0.1.<Release run number + 1000>` and `sha-<full released SHA>` tags; versions up to `0.1.329` used the CI run number, and the offset keeps new versions above them. Retries reuse the version. The git tag is reserved against the released SHA before publishing; a mismatching tag fails the release. A GitHub Release is published after the image pushes succeed. Rerunning a failed Release completes the same version.

`latest` is updated only when the released SHA is still main's tip, so late older runs do not replace newer source with older source. Deployments should select an explicit image version. No version-bump commits are needed; gaps in the version sequence are expected because a skipped or failed Release run also consumes a run number.

The release also carries the `prdesk` command line client, statically linked and built with `-trimpath`, for darwin and linux on arm64 and amd64, alongside a `SHA256SUMS` covering them. The version is compiled in, so `prdesk version` identifies the release a binary came from. Assets upload with `--clobber` so rerunning a failed release republishes them rather than refusing on the ones that already landed. `scripts/install-cli.sh` consumes these.

Publishing uses the repository `GITHUB_TOKEN` with `packages: write` and `contents: write`, without separate registry credentials. New GHCR packages are private; repository access is linked by OCI source labels. The application image has revision and version labels.

## Running the image

Configure application secrets in the deployment environment, never in build arguments. The Go process serves both the embedded frontend and `/api` on `PORT` (default 8080). PostgreSQL must be reachable from the application. Set `WEB_ORIGIN` to the browser-facing URL and register its `/api/v1/auth/github/callback` as the GitHub App callback.

The production frontend uses same-origin `/api` requests, so the image works at different hostnames without rebuilding. There is no separate web image or Nginx service. `VITE_API_URL` can override this for custom builds; local Vite development defaults to `http://localhost:8080`. `make production` runs this architecture locally.

## Deployment

Nothing in this repository deploys. The images it publishes are nonetheless picked up automatically, so merging to main ships to production without anyone acting.

`argocd-image-updater` watches `ghcr.io/yldm-ai/pr-desk` and commits the new version to `yldm-ai/yldm-platform` under `infra/k8s/applications/app/pr-desk`. Argo CD serves that path as the `app-pr-desk` application with automated sync, self-heal and prune, so the commit rolls the `app/app-pr-desk` deployment without anyone acting. Observed end to end, a release published at 17:29:47Z reached a running pod at 17:30:51Z — about one minute.

The deployment carries `reloader.stakater.com/auto`, so a configuration change restarts it as well.

That path is owned by the platform repository and can change without a change here. Confirm what is actually running rather than inferring it from a release: `kubectl get pod -n app -l app=pr-desk -o jsonpath='{.items[*].spec.containers[*].image}'`. Rolling back means pinning the previous version in the platform repository, not reverting here.
