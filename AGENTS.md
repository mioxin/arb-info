# Project workflow

- Write all published project material in English, including repository documentation, commits, issues, pull requests, and GitHub comments. Communicate with the project owner in Russian.
- Open an epic before starting each development stage. Break it into linked GitHub tasks, with subtasks where needed. Assign the epic and every task and subtask to `mioxin` in GitHub.
- On each issue, fill the title, body, assignee, labels, milestone, and parent relationship where applicable. Set the issue type and Project fields when configured and applicable. Include deliverables, dependencies, acceptance criteria, and verification steps in the body.
- After the owner approves an epic, have subagents take tasks in dependency order. The integrator coordinates handoffs and consolidation. A reviewer verifies the integrated result against the epic's acceptance criteria.
- Before pushing, run `make ci-local`, which runs every pull request workflow check locally; between fixes, run the faster `make ci-quick`. See "Local CI" in README.md.
