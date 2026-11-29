# GitHub operations

Read before the first GitHub write (CLAUDE.md, "GitHub operations"). Sessions use `gh`.

| Operation | Command (`gh`) |
|---|---|
| Read an issue and its comments | `gh issue view <n> --comments` |
| Comment on an issue or PR | `gh issue comment` / `gh pr comment` |
| Change labels | `gh issue edit --add-label/--remove-label` |
| Create a sub-issue and link it | `gh issue create`, then `gh api -X POST repos/keepia/archive/issues/N/sub_issues -F sub_issue_id=<issue .id>` |
| Open a PR with a label | `gh pr create --label <l>` |
| Read a PR and its diff | `gh pr view`, `gh pr diff` |
| Read check status once | `gh pr checks <n>` |
| Coordinator waits for CI (first wait until the checks appear) | background `gh pr checks <n> --watch --interval 120 >/dev/null 2>&1; gh pr checks <n>` |
| Merge | `gh pr merge <n> --squash --match-head-commit <sha>` |
| Create a milestone | `gh api -X POST repos/keepia/archive/milestones -f title=1.3.0 -f description='<goal>'` |
| Rename or close a milestone | `gh api -X PATCH repos/keepia/archive/milestones/<number> -f title=<X.Y.Z>` / `-f state=closed` |
| List milestones (with numbers) | `gh api 'repos/keepia/archive/milestones?state=all'` |
| Assign an issue or PR to a milestone | `gh issue edit <n> --milestone 1.3.0` (`gh pr edit` for a PR) |
