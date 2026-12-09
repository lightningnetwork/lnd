#!/usr/bin/env bash

set -euo pipefail

# Use the event's exact comparison, which includes changes from preceding PRs.
# GitHub's compare API caps the file list at 300, so use full CI at the cap.
base=$1
head=$2
head_ref=$3
base_ref=$4
full=true

if [[ "$base" =~ ^[a-f0-9]{40}$ && "$head" =~ ^[a-f0-9]{40}$ &&
    "$head_ref" =~ /pr-([0-9]+)- && "$base_ref" == refs/heads/* ]]; then
    pr_number=${BASH_REMATCH[1]}
    if changes=$(gh api "repos/$GITHUB_REPOSITORY/compare/$base...$head"); then
        if jq -e --arg base "$base" '
            .status == "ahead" and .merge_base_commit.sha == $base and
            (.files | length > 0 and length < 300) and
            ([.files[] | .filename, .previous_filename // empty] |
                all(type == "string" and
                    (test("^(\\.github/|build/|channeldb/|discovery/|graph/|invoices/|itest/|kvdb/|lntest/|lnwallet/|scripts/|sqldb/|sweep/|watchtower/|Makefile$|go\\.(mod|sum|work)(\\.sum)?$|[^/]+\\.go$)") | not)))
        ' <<< "$changes" >/dev/null; then
            # A full-ci label anywhere in the current queue conservatively
            # requests backend coverage. Require the target PR to be present
            # so a stale or incomplete queue lookup cannot reduce coverage.
            if queue=$(gh api graphql \
                -f owner="${GITHUB_REPOSITORY%/*}" \
                -f repo="${GITHUB_REPOSITORY#*/}" \
                -f branch="${base_ref#refs/heads/}" \
                -f query='query($owner:String!, $repo:String!, $branch:String!) {
                  repository(owner:$owner, name:$repo) {
                    mergeQueue(branch:$branch) {
                      entries(first:100) {
                        pageInfo { hasNextPage }
                        nodes {
                          pullRequest {
                            number
                            labels(first:100) {
                              pageInfo { hasNextPage }
                              nodes { name }
                            }
                          }
                        }
                      }
                    }
                  }
                }'); then
                if jq -e --argjson pr "$pr_number" '
                    .data.repository.mergeQueue.entries |
                    .pageInfo.hasNextPage == false and
                    any(.nodes[]; .pullRequest.number == $pr) and
                    all(.nodes[];
                        .pullRequest.labels.pageInfo.hasNextPage == false and
                        all(.pullRequest.labels.nodes[]; .name != "full-ci"))
                ' <<< "$queue" >/dev/null; then
                    full=false
                fi
            fi
        fi
    fi
fi

echo "Additional backend tests: $full"
echo "merge-backends=$full" >> "$GITHUB_OUTPUT"
