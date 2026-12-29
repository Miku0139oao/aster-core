#!/usr/bin/env bash
# 滾動預發布的切換。舊版在草稿完整上傳並核對前都不會被動到。
#   publish-prerelease.sh prepare            清掉上次留下的草稿,並判斷要不要略過
#   publish-prerelease.sh swap <release-id>  用草稿取代目前的預發布
set -euo pipefail
: "${GITHUB_REPOSITORY:?}" "${GITHUB_SHA:?}" "${TAG:?}"
api="repos/$GITHUB_REPOSITORY"

release_ids() { # <tag> <draft: true|false>
  gh api --paginate "$api/releases?per_page=100" \
    --jq ".[] | select(.tag_name == \"$1\" and .draft == $2) | .id"
}

case "${1:?}" in
  prepare)
    for id in $(release_ids "$TAG-next" true); do
      gh api --method DELETE "$api/releases/$id"
    done
    # 重跑舊的 run 不可以把預發布倒退回舊 commit。
    current="$(git rev-parse --verify --quiet "refs/tags/$TAG^{commit}" || true)"
    if [[ -n "$current" && "$current" != "$GITHUB_SHA" ]] &&
      git merge-base --is-ancestor "$GITHUB_SHA" "$current"; then
      echo "::notice::$TAG already points at newer commit $current; skip"
      echo "skip=true" >> "$GITHUB_OUTPUT"
    else
      echo "skip=false" >> "$GITHUB_OUTPUT"
    fi
    ;;
  swap)
    new_id="${2:?}"
    find bin -maxdepth 1 -type f -printf '%f\n' | LC_ALL=C sort > expected-assets.txt
    gh api --paginate "$api/releases/$new_id/assets?per_page=100" --jq '.[].name' | LC_ALL=C sort > uploaded-assets.txt
    diff -u expected-assets.txt uploaded-assets.txt

    old_ids="$(release_ids "$TAG" false)"
    tag_ref="$(gh api "$api/git/matching-refs/tags/$TAG" --jq ".[] | select(.ref == \"refs/tags/$TAG\") | .ref")"
    # 空窗從這裡開始,到下面的 PATCH 成功為止。
    for id in $old_ids; do
      gh api --method DELETE "$api/releases/$id"
    done
    if [[ -n "$tag_ref" ]]; then
      gh api --method DELETE "$api/git/refs/tags/$TAG"
    fi
    for attempt in 1 2 3 4 5 6; do
      if gh api --method PATCH "$api/releases/$new_id" \
        -f tag_name="$TAG" -f name="$TAG" -f target_commitish="$GITHUB_SHA" \
        -F draft=false -F prerelease=true -f make_latest=false --jq .html_url; then
        exit 0
      fi
      sleep $((attempt * 2))
    done
    echo "::error::draft $new_id is complete but was not published; publish it by hand as tag $TAG" >&2
    exit 1
    ;;
  *)
    echo "unknown command: $1" >&2
    exit 1
    ;;
esac
