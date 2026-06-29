# patto-jira-sync

Sync Jira sprint tasks into [patto](https://github.com/ompugao/patto) (`.pn`) note files via [acli](https://github.com/atlassian/acli) (Atlassian CLI).

## What it does

- Fetches issues from your active Jira sprint assigned to you
- Inserts new issues at the head of a `.pn` file with proper patto `{@task}` annotations, Jira links, and `#KEY` anchors
- Updates the patto status of existing entries when Jira status changes
- Preserves hand-written notes under each task
- Supports parent/subtask hierarchy (subtasks indented under their parent)
- Respects manually set `paused` status (never overwritten by sync)
- Idempotent: safe to run repeatedly

## Prerequisites

- [acli](https://github.com/atlassian/acli) installed and authenticated (`acli jira auth login --web`)

## Install

### Using [mise](https://mise.jdx.dev)

```bash
mise use -g github:ompugao/patto-jira-sync
```

### From source

```bash
go install github.com/ompugao/patto-jira-sync@latest
```

### Download binary

Grab a prebuilt binary from [GitHub Releases](https://github.com/ompugao/patto-jira-sync/releases).

## Usage

```
patto-jira-sync [flags] <file.pn>

Flags:
  --site <host>       Jira site hostname (e.g. myteam.atlassian.net)  [required]
  --project <key>     Jira project key (e.g. PROJ)                    [required]
  --jql <query>       Custom JQL query (overrides default sprint query)
  --dry-run           Show what would change without writing the file
  -h, --help          Show this help
```

### Examples

```bash
# Sync active sprint tasks
patto-jira-sync --site myteam.atlassian.net --project PROJ tasks.pn

# Preview changes
patto-jira-sync --site myteam.atlassian.net --project PROJ --dry-run tasks.pn

# Custom JQL
patto-jira-sync --site myteam.atlassian.net --project PROJ \
  --jql "project = PROJ AND status = 'In Progress'" tasks.pn
```

### Output format

Each synced issue becomes a patto line:

```
[PROJ-123 Issue summary https://myteam.atlassian.net/browse/PROJ-123] {@task status=doing} #PROJ-123
	[PROJ-124 Subtask summary https://myteam.atlassian.net/browse/PROJ-124] {@task status=todo} #PROJ-124
```

### Status mapping

| Jira status category | Patto status |
|---------------------|--------------|
| To Do / New         | `todo`       |
| In Progress         | `doing`      |
| Done                | `done`       |

## License

MIT
