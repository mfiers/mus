#!/usr/bin/env bash
#
# Mirror a signed release to the KU Leuven GitLab (gitlab.kuleuven.be).
# Driven by `make publish` AFTER the Codeberg publish, and only when a
# GITLAB_TOKEN is set — Codeberg remains the primary download source for
# `mus upgrade` / install.sh. This script just mirrors the same signed
# artifacts onto GitLab so they can be fetched manually from the KUL network
# (which is much faster than Codeberg there).
#
# Mechanism: each artifact is uploaded to the project's generic package
# registry (package "mus", version = the release version), then attached to
# the GitLab Release as an asset link pointing at the package file. The bytes
# are hosted ON gitlab.kuleuven.be — this is a real mirror, not a cross-link.
#
# Preconditions (enforced):
#   - dist/ holds the artifacts from `make release VERSION=$1` (same set the
#     Codeberg publish uploads).
#   - $GITLAB_TOKEN is set with `api` scope on $GITLAB_PROJECT.
#   - The git tag v$VERSION exists locally and on origin.
#
# Idempotent: re-uploading a generic-package file that already exists is
# tolerated; the release + asset links are created if missing.
#
# This script NEVER fails the overall publish on its own — the caller invokes
# it best-effort. But run directly, it exits non-zero on a real error so the
# maintainer sees it.

set -euo pipefail

VERSION="${1:-}"
GITLAB_HOST="${GITLAB_HOST:-gitlab.kuleuven.be}"
GITLAB_PROJECT="${GITLAB_PROJECT:-bdslab/mus}"
TOKEN="${GITLAB_TOKEN:-}"

if [ -z "$VERSION" ]; then
    echo "usage: $0 VERSION (e.g. 0.2.57)" >&2
    exit 2
fi
if [ -z "$TOKEN" ]; then
    echo "GITLAB_TOKEN not set — skipping GitLab mirror (Codeberg remains primary)" >&2
    exit 0
fi

TAG="v$VERSION"
API="https://$GITLAB_HOST/api/v4"
# URL-encode the project path (bdslab/mus -> bdslab%2Fmus).
PROJECT_ENC=$(printf '%s' "$GITLAB_PROJECT" | sed 's#/#%2F#g')
PKG_BASE="$API/projects/$PROJECT_ENC/packages/generic/mus/$VERSION"

# --- assertions --------------------------------------------------------------

[ -d dist ] || { echo "dist/ does not exist — run 'make release VERSION=$VERSION' first" >&2; exit 1; }

required=(
    "dist/mus-linux-amd64"
    "dist/mus-linux-arm64"
    "dist/mus-darwin-arm64"
    "dist/SHA256SUMS"
    "dist/SHA256SUMS.sig"
)
for f in "${required[@]}"; do
    [ -f "$f" ] || { echo "missing $f — run 'make release VERSION=$VERSION'" >&2; exit 1; }
done

git rev-parse --verify --quiet "$TAG" >/dev/null \
    || { echo "git tag $TAG does not exist locally" >&2; exit 1; }
git ls-remote --tags origin "$TAG" | grep -q "$TAG" \
    || { echo "tag $TAG not on origin — run 'git push origin $TAG'" >&2; exit 1; }

# Confirm the token can see the project (and fail early with a clear message).
proj_status=$(curl -sS -m 30 -o /dev/null -w '%{http_code}' \
    -H "PRIVATE-TOKEN: $TOKEN" "$API/projects/$PROJECT_ENC" || true)
if [ "$proj_status" != "200" ]; then
    echo "GitLab project $GITLAB_PROJECT not accessible with GITLAB_TOKEN (HTTP $proj_status)" >&2
    echo "  token needs 'api' scope on $GITLAB_PROJECT" >&2
    exit 1
fi

echo "==> mirroring $TAG to $GITLAB_HOST/$GITLAB_PROJECT"

# --- upload artifacts to the generic package registry ------------------------

# The set to mirror: binaries, their sigs (if present), and the checksums.
assets=(
    "dist/mus-linux-amd64"
    "dist/mus-linux-arm64"
    "dist/mus-darwin-arm64"
    "dist/mus-linux-amd64.sig"
    "dist/mus-linux-arm64.sig"
    "dist/mus-darwin-arm64.sig"
    "dist/SHA256SUMS"
    "dist/SHA256SUMS.sig"
)

# asset-link JSON fragments accumulate here for the release call.
links_json=""

echo "==> uploading package files"
for f in "${assets[@]}"; do
    [ -f "$f" ] || continue
    name=$(basename "$f")
    # PUT uploads (and overwrites) a generic-package file.
    status=$(curl -sS -m 600 -o /dev/null -w '%{http_code}' \
        -H "PRIVATE-TOKEN: $TOKEN" \
        --upload-file "$f" \
        "$PKG_BASE/$name" || true)
    case "$status" in
        200|201) printf "    + %s\n" "$name" ;;
        *) echo "upload $name failed: HTTP $status" >&2; exit 1 ;;
    esac
    url="$PKG_BASE/$name"
    frag=$(printf '{"name":"%s","url":"%s","link_type":"package"}' "$name" "$url")
    if [ -z "$links_json" ]; then links_json="$frag"; else links_json="$links_json,$frag"; fi
done

# --- create the release (idempotent) ----------------------------------------

# Release notes: prefer doc/release-notes/$TAG.md, else the tag body.
notes=""
if [ -f "doc/release-notes/$TAG.md" ]; then
    notes=$(cat "doc/release-notes/$TAG.md")
elif tag_msg=$(git tag -l --format='%(contents:body)' "$TAG" 2>/dev/null) && [ -n "$tag_msg" ]; then
    notes="$tag_msg"
else
    notes="Signed release $TAG (mirror of the Codeberg release)."
fi
notes_json=$(python3 -c 'import json,sys; print(json.dumps(sys.stdin.read()))' <<< "$notes")

# Does the release already exist?
rel_status=$(curl -sS -m 30 -o /dev/null -w '%{http_code}' \
    -H "PRIVATE-TOKEN: $TOKEN" "$API/projects/$PROJECT_ENC/releases/$TAG" || true)

if [ "$rel_status" = "200" ]; then
    echo "==> release $TAG exists — syncing asset links"
    # Add each asset link; a duplicate link name returns 400/409 which we tolerate.
    for f in "${assets[@]}"; do
        [ -f "$f" ] || continue
        name=$(basename "$f")
        url="$PKG_BASE/$name"
        st=$(curl -sS -m 30 -o /dev/null -w '%{http_code}' \
            -H "PRIVATE-TOKEN: $TOKEN" \
            --data-urlencode "name=$name" \
            --data-urlencode "url=$url" \
            --data "link_type=package" \
            "$API/projects/$PROJECT_ENC/releases/$TAG/assets/links" || true)
        case "$st" in
            200|201) printf "    + link %s\n" "$name" ;;
            400|409) printf "    = link %s (exists)\n" "$name" ;;
            *) echo "    ! link $name: HTTP $st (non-fatal)" >&2 ;;
        esac
    done
else
    echo "==> creating release $TAG"
    payload=$(printf '{"tag_name":"%s","name":"mus %s","description":%s,"assets":{"links":[%s]}}' \
        "$TAG" "$VERSION" "$notes_json" "$links_json")
    status=$(curl -sS -m 60 -o /tmp/gl_rel_resp -w '%{http_code}' \
        -H "PRIVATE-TOKEN: $TOKEN" \
        -H "Content-Type: application/json" \
        --data "$payload" \
        "$API/projects/$PROJECT_ENC/releases" || true)
    case "$status" in
        201) echo "    created release $TAG" ;;
        *) echo "create release failed: HTTP $status" >&2; cat /tmp/gl_rel_resp >&2 2>/dev/null; exit 1 ;;
    esac
fi

echo
echo "Mirrored: https://$GITLAB_HOST/$GITLAB_PROJECT/-/releases/$TAG"
