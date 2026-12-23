#!/bin/bash
# Compare the PR merge commit with its base. Include both sides of renames
# so moving code into a Markdown file still runs the full suite.
set -euo pipefail
if git diff --quiet --no-renames HEAD^1 HEAD -- . \
	':(exclude,top,glob)*.md' ':(exclude,top,glob)docs/**/*.md'; then
	git diff --check HEAD^1 HEAD
	echo 'docs=true' >> "$GITHUB_OUTPUT"
fi
