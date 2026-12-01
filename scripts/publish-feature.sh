#!/usr/bin/env bash
# publish-feature.sh <dev-sha> — the ONE correct way to publish a dev commit.
#
# main (dev, full history) and public (clean history) share NO common ancestor:
# never `git push origin main` (non-FF reject) and NEVER `git rebase origin/main`
# from main (it replays the entire dev history from the root). This script encodes
# the only safe path: cherry-pick the feature commit onto `public`, re-author it
# with the public identity, audit, and fast-forward-push public:main.
#
# The [release]/[release:minor]/[release:major] marker must be ON ITS OWN LINE in
# the PUBLIC commit (release CI reads the public branch); a marker in the dev
# commit alone does nothing. This script carries the dev message over (minus
# private trailers), so put the marker in the dev commit message and it arrives.
set -euo pipefail

PUB_NAME="imhassla"
PUB_EMAIL="imhassla@users.noreply.github.com"

SHA="${1:?usage: publish-feature.sh <dev-sha>   (a commit on the dev branch)}"
git rev-parse --verify --quiet "$SHA^{commit}" >/dev/null || { echo "no such commit: $SHA"; exit 1; }
[ -z "$(git status --porcelain)" ] || { echo "working tree not clean — commit or stash first"; exit 1; }

DEV=$(git branch --show-current)
[ "$DEV" != "public" ] || { echo "run this from the dev branch, not public"; exit 1; }

cleanup() { git checkout -q "$DEV" 2>/dev/null || true; }
trap cleanup EXIT

git fetch -q origin

# public must contain origin/main (a collaborator/CI may have pushed) — ff-only,
# never merge: any divergence here needs human eyes, not automation.
git checkout -q public
git merge --ff-only -q origin/main 2>/dev/null || {
  git merge-base --is-ancestor origin/main public || {
    echo "public and origin/main have DIVERGED — resolve manually before publishing"; exit 1; }
}

git cherry-pick --no-commit "$SHA" || {
  git cherry-pick --abort 2>/dev/null || git reset -q --hard HEAD
  echo "cherry-pick of $SHA did not apply cleanly — public tree has drifted from dev; resolve manually"
  exit 1
}

# Carry the dev message minus private trailers (session links). The release
# marker line, if present, survives verbatim.
MSG=$(git log -1 --format=%B "$SHA" | grep -v '^Claude-Session:')

GIT_AUTHOR_NAME="$PUB_NAME" GIT_AUTHOR_EMAIL="$PUB_EMAIL" \
GIT_COMMITTER_NAME="$PUB_NAME" GIT_COMMITTER_EMAIL="$PUB_EMAIL" \
git commit -q -F - <<<"$MSG"

# Audit before anything leaves the machine: the new commit must carry ONLY the
# public identity, and the push must be a fast-forward.
IDENT=$(git log -1 --format='%an <%ae> %cn <%ce>')
[ "$IDENT" = "$PUB_NAME <$PUB_EMAIL> $PUB_NAME <$PUB_EMAIL>" ] || {
  echo "identity audit FAILED ($IDENT) — rolling back"; git reset -q --hard HEAD^; exit 1; }
git log -1 --format=%B | grep -q 'Claude-Session:' && {
  echo "private trailer survived — rolling back"; git reset -q --hard HEAD^; exit 1; }
git merge-base --is-ancestor origin/main public || {
  echo "push would not be fast-forward — rolling back"; git reset -q --hard HEAD^; exit 1; }

if git log -1 --format=%B | grep -qE '^\[release(:(patch|minor|major))?\]$'; then
  echo "release marker present → CI will tag, build, and bump the brew tap"
else
  echo "no release marker → plain push, no release"
fi

git push origin public:main
git checkout -q "$DEV"
trap - EXIT

echo "published $(git rev-parse --short public) → origin/main"
echo "verify:  gh run list --repo imhassla/open-agent --branch main --limit 1"
echo "         gh release view --repo imhassla/open-agent"
