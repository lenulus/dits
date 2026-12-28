# CLI Reference

## Global

```
dits [command]
```

DITS is a local-first, event-sourced distributed coordination system.

### Exit status

| Status | Meaning |
|--------|---------|
| 0 | It worked. For `work ready`: something is ready |
| 1 | It failed; standard error says why |
| 3 | Nothing is ready yet, but there is unfinished work (`work ready`, `work lease --next`) |
| 4 | There is no unfinished work, so nothing to wait for (`work ready`, `work list`, `work lease --next`) |

With `--kind`, 3 and 4 are about that kind only. An item that is done but still needs a review is unfinished. `work list` gives 4 only without `--all` and `--status`. If the server does not answer and all work known here is finished, `ready` and `list` give 3, not 4, as there may be new work. With 3 and 4, `ready` and `list` still write their message, or `[]` with `--json`, to standard output.

### Several agents in one project

Any number of commands can run at once; writes wait for each other. To keep agents apart, each needs an identity:

- `--as <name>` on every command, or the environment variable `DITS_AGENT`, makes a command act as that agent. The first use creates its identity and gives it that name; if whoever ran `dits init` has that name, it means them. `dits-mcp` takes `--as` and `DITS_AGENT` too.
- `--model <name>`, or the environment variable `DITS_MODEL`, says which model the agent runs on. It is kept with the comments, observations, findings, plans, evals and files that the agent adds. `dits-mcp` takes both too.
- In a linked git worktree, commands use the project of the main worktree, as an agent named after the directory, unless told otherwise.
- Else commands act as whoever ran `dits init`.

Agent identities are in `.dits/agents/`. Keep `.dits` out of git: it holds private keys. `dits init` sees to that.

---

## dits init

Initialize a new DITS project in the current directory.

```
dits init --project <KEY> [--name <your name>]
```

| Flag | Short | Required | Description |
|------|-------|----------|-------------|
| `--project` | `-p` | Yes | Project key (e.g., MYPROJ). Uppercased automatically. |
| `--name` | `-n` | No | Your name here, for others to use. See `dits identity name`. |

Creates `.dits/` with `config.json`, `identity.json` (Ed25519 keypair), `dits.db`, and default meta config.

---

## dits work

Primary command tree for managing work items.

Every command takes `--json`. For a change, it prints an object with the item's `id` and any IDs that later commands need, such as `lease_id` or `attempt_id`. For `list`, `ready` and `show`, it prints the items without their empty fields. `dits identity` commands and `dits sync` take `--json` too.

A failed command prints its reason to stderr and exits with status 1.

### dits work create

```
dits work create <title> [flags]
```

| Flag | Short | Required | Default | Description |
|------|-------|----------|---------|-------------|
| `--title` | `-t` | | | The title, if not given as the argument |
| `--body` | `-b` | No | | Description |
| `--label` | `-l` | No | | Labels (comma-separated or repeated) |
| `--kind` | `-k` | No | `task` | Work kind (task, issue, investigation, execution, plan, decision, handoff, eval) |
| `--priority` | `-p` | No | `medium` | low, medium, high or critical |
| `--parent` | | No | | ID of the item this is part of |
| `--depends-on` | | No | | IDs of items that must be done first (comma-separated or repeated) |

Kind is validated against meta config.

### dits work list

```
dits work list [flags]
```

Aliases: `ls`

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--status` | `-s` | | Filter by status |
| `--kind` | `-k` | | Filter by kind |
| `--all` | `-a` | `false` | Include closed work items |
| `--offline` | | `false` | Show what is known here, without asking the server |

If the project has a server, `list`, `ready`, `inbox` and `show` sync first, so that they show what others did. This also sends your own changes. If the server does not answer within 5 seconds, they show what is known here and note on standard error how old that is. `--offline` skips the sync.

### dits work ready

```
dits work ready [--kind <kind>] [--limit <n>] [--offline]
```

Lists the items you can pick up now, in the order to do them: highest priority first, then those that hold up more items, then oldest. An item counts as urgent as the most urgent one it holds up. Left out are items that are:
- blocked, leased, already completed or failed for good
- waiting for an unfinished item they depend on or are blocked by
- parents of unfinished items

Each item comes with its description, shortened if it is long, and a note of what else `dits work show` has on it, such as comments or earlier attempts. The end says how many items are not ready; `dits work list` shows why. At most 10 items are listed unless you give `--limit` (`0`: all); `--json` lists all by default.

### dits work inbox

```
dits work inbox [--offline]
```

Lists what is waiting on you: handoffs to you, plans and reviews that others want answered, results of items you created or completed that are not closed yet, and unfinished items you have leased or are assigned.

### dits work priority

```
dits work priority <id> <low|medium|high|critical>
```

### dits work show

```
dits work show <id> [--offline]
```

Accepts shared ID (`PROJ-1`) or canonical ID (`wrk_01...`). Displays full work item details including coordination state, artifacts, attempts, checkpoints, observations, findings, comments, and local overlay data.

### dits work comment

```
dits work comment <id> <text>
```

### dits work close

```
dits work close <id>
```

Closes an item that has no attempt, or that `complete` left open.

### dits work reopen

```
dits work reopen <id>
```

### dits work status

```
dits work status <id> <status>
```

The status must belong to the workflow of the item's kind, and the workflow must allow the move. See `dits meta workflow show`.

Status is validated against the meta workflow. Available statuses depend on the work item's kind and its associated workflow.

### dits work label-add / label-remove

```
dits work label-add <id> <label-slug>
dits work label-remove <id> <label-slug>
```

### dits work assign / unassign

```
dits work assign <id> <name or actor ID>
dits work unassign <id> <name or actor ID>
```

### dits work link / unlink

```
dits work link <id> <relation-type> <target-id>
dits work unlink <id> <relation-type> <target-id>
```

Relation type is validated against meta config. Default types: `blocks`, `blocked_by`, `depends_on`, `parent_of`, `child_of`, `relates_to`, `duplicates`, `derived_from`, `supersedes`.

### dits work attach / download / detach

```
dits work attach <id> <file-path> [--type <type>] [--role <role>] [--tool <name>]
dits work download <id> [<file or artifact ID>] [--output <file or directory>]
dits work detach <id> <artifact-id>
```

Computes SHA256 hash, stores blob locally, creates `artifact_added` event. Max file size: 50MB. `--type` is one of the project's artifact types (`dits meta show`), `--role` is evidence, proposal, intermediate_output, final_output, review_input or debug_trace, and `--tool` names what made the file.

---

`download` saves a file that someone attached. The file can be left out if the item has only one. Existing files are not overwritten.

## Coordination Commands

A main text shown as an argument, such as the summary of `checkpoint`, can also be given as a flag (`--summary`, `--error`, `--reason`, `--statement`, `--scope`, and `--body` for `comment`).

### dits work lease

```
dits work lease <id> [--offline]
dits work lease --next [--wait[=<duration>]] [--kind <kind>] [--offline]
```

Leases a work item. Duration determined by meta lease policy for the work kind (default 1800s). Fails if already leased, or closed. This also begins an execution attempt, unless you continue one of your own that was interrupted, or the item is already completed.

`--next` leases the item you should do next, and shows its description, so that you need neither `ready` nor `show`. It takes your own interrupted work first, then what is assigned to you, then the first item of `dits work ready` that is not assigned or handed to someone else. Agents that ask at the same time get different items. It fails, and says why, if you still hold an item, if nothing is free, or if all work is finished.

With `--wait`, it waits if nothing is free, for up to 100 seconds or for the duration given, as in `--wait=10m` (with the equals sign). It looks again as soon as the server says that something changed, or every few seconds if there is no server or it is too old for that, so an agent needs no loop of its own. It returns at once if all work is finished. If time runs out, it fails, and can be run again.

If the project has a server, this command syncs, and the server decides who gets the lease: of several that ask at once, one succeeds. If the server cannot be reached, the command fails. `--offline` leases anyway, but someone else may then do the same work; after a sync, one of the leases wins.

`lease`, `lease-renew`, `lease-release`, `start`, `checkpoint`, `complete`, `fail` and `close` also sync afterwards, so that others know who has the work. If that fails, the change stands and the command says so. Other changes go with the next sync: `dits sync`, or a command that shows items.

An attempt still running when its lease ends was interrupted. The item is ready again, and shows in the inbox of whoever was working on it:
- If they lease it, the same attempt goes on, without another `start`.
- If someone else leases it, the interrupted attempt is marked `abandoned`, and they start their own.

### dits work lease-renew

```
dits work lease-renew <id> [--duration <30m>]
```

Extends your active lease to `--duration` from now (default: the kind's lease policy, or 1800s). Never shortens a lease. Fails if the lease has expired or belongs to another actor, or if it would exceed the policy's `max_duration_sec` (per renewal) or `max_renewals`. Kinds without a policy allow up to 3600s per renewal and any number of renewals.

### dits work lease-release

```
dits work lease-release <id> [--reason <text>]
```

If your attempt has a checkpoint, it stays, and whoever leases the item next is told to carry on from there. Without one, it ends as abandoned.

### dits work start

```
dits work start <id>
```

Begins another execution attempt after one failed. The first attempt begins with the lease, so you rarely need this: `checkpoint` and `complete` also begin one if none is running. If one is running, nothing changes. Generates a unique AttemptID. Display-order attempt numbers are derived during materialization, not assigned by the client.

### dits work complete

```
dits work complete <id> [<summary>] [--keep-open]
```

If your lease has run out, `complete`, `fail` and `checkpoint` first ask the server whether you still have the item. If nobody took it, you get the lease back and the work is recorded. If someone else took it over, the command fails, says who, and records nothing, so that the work is not done twice. If the server cannot be reached, the work is recorded, with a warning.

Finishes an item: completes the current execution attempt, closes the item and releases your lease. Requires the lease. Items that waited for it are then ready.

The item stays open, but out of the ready queue, if:
- its kind requires approvals that it does not have (`dits meta review-policy`), or a requested review has no verdict yet
- its workflow does not allow closing it from its current status
- you give `--keep-open`, for example because someone has to evaluate the result first

Then `dits work close` closes it once the result is accepted. `dits work reopen` queues it again, as does a verdict that rejects the work, even if the item is closed.

### dits work fail

```
dits work fail <id> <error> [--retryable]
```

Fails the current execution attempt. `--retryable` signals that a new attempt is appropriate. Without it, the item leaves the ready queue until `dits work reopen`.

### dits work checkpoint

```
dits work checkpoint <id> <summary> [--progress <float>]
```

Records a checkpoint on the current attempt. Progress is 0.0 - 1.0.

Also renews your lease for the default duration and prints when it expires. If the kind's policy sets `max_renewals`, this happens only once less than half the default duration is left. When no renewals remain, the checkpoint is still recorded.

### dits work block / unblock

```
dits work block <id> <reason>
dits work unblock <id> [--reason <text>]
```

### dits work observe

```
dits work observe <id> <summary>
```

Records an observation (unstructured note about something noticed).

### dits work finding

```
dits work finding <id> <statement> [--confidence <float>] [--evidence <file or artifact ID>,...]
dits work finding-retract <id> --reason <text> [--finding-id <id>]
```

Records a structured finding (epistemic assertion). Confidence is 0.0 - 1.0, default 0.5. `--evidence` names files attached to the item that show it. `finding-retract` takes a finding back; it stays in the history, marked as retracted. Its ID, from `dits work show`, can be left out if there is only one.

### dits work plan

```
dits work plan <id> --summary <text> --plan <text>
```

Proposes a plan for the work item.

### dits work handoff

```
dits work handoff <id> --to <actor-id> --context <text>
```

Hands off the work item to another actor. `--to` is their name or actor ID (see `dits identity list`). Only that actor can answer.

### dits work handoff-accept / handoff-reject

```
dits work handoff-accept <id> [--handoff-id <id>] [--comment <text>]
dits work handoff-reject <id> --reason <text> [--handoff-id <id>]
```

Answers a handoff addressed to you. Accepting doesn't lease the item. The ID can be left out if only one is pending.

### dits work plan-accept / plan-reject

```
dits work plan-accept <id> [--plan-id <id>] [--comment <text>]
dits work plan-reject <id> --reason <text> [--plan-id <id>]
```

Decides a proposed plan. The ID can be left out if only one is pending.

### dits work review

```
dits work review <id> <scope>
```

Requests a review of the work item (human judgment).

### dits work review-complete

```
dits work review-complete <id> --verdict <approve|request_changes|reject> [--review-id <id>] [--comment <text>]
```

Records the reviewer's verdict. `request_changes` and `reject` return completed work to the ready queue, and reopen the item if it was closed. A verdict becomes stale when the item is reopened or another attempt completes. The ID can be left out if only one review is pending.

### dits work eval-request

```
dits work eval-request <id> --scope <text> [--subject <ref>] [--subject-kind <kind>] [--rubric-ref <ref>]
```

Requests a machine evaluation. Subject ref can be a content hash, work item ID, or artifact ID. Subject kind: work_item, artifact, attempt, finding, plan.

### dits work eval-complete

```
dits work eval-complete <id> --verdict <pass|fail|partial> [--eval-id <id>] [--subject <ref>] [--subject-kind <kind>] [--rubric-ref <ref>] [--summary <text>] [--metrics <json>] [--metrics-file <path>]
```

Completes an eval with a machine-generated verdict. Metrics can be inline JSON or a file path. The ID can be left out if only one eval is pending, and the subject and rubric are those of the request unless given.

### dits work retain

```
dits work retain <id> --subject <ref> --subject-kind <kind> [--reason <text>] [--eval-ref <eval-id>]
```

Marks an output (attempt, artifact) as the retained/accepted result. Optionally references the eval that informed this decision.

### dits work discard

```
dits work discard <id> --subject <ref> --subject-kind <kind> [--reason <text>]
```

Marks an output as discarded/superseded. If the discarded ref is the currently retained output, clears the retained ref.

---

## dits sync

```
dits sync [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--server` | `-s` | Server URL (overrides config) |
| `--accept-bad-signatures` | | Take changes from the server even if they are not signed by who they name |

Pushes local events to server, pulls remote events, transfers missing blobs in both directions. On first use with `--server`, saves the URL to config.

Events from the server are checked too. If one has a signature that is wrong for the actor it names, nothing is taken and the command fails: someone changed the event, or wrote it in another's name. Events that are unsigned, or whose key the server does not send, are taken, and the command says how many there were.

---

## dits remote

### dits remote set

```
dits remote set <url>
```

Changing the URL doesn't carry the access token over: run `dits remote set-token` again.

### dits remote set-token

```
dits remote set-token [--clear]
```

Reads the server's access token from standard input and stores it in `.dits/remote-token.json`, readable only by you. It is sent only to the remote configured at the time. The `DITS_TOKEN` environment variable takes precedence and is sent to whichever server you sync with.

### dits remote show

```
dits remote show
```

---

## dits meta

### dits meta show

```
dits meta show
```

Displays project key, version, work kinds, workflows, labels, priorities, artifact types, evidence types, relation types, and policies.

### dits meta label add / remove / list

```
dits meta label add <slug> [--name <name>] [--color <hex>]
dits meta label remove <slug>
dits meta label list
```

### dits meta type add / list

```
dits meta type add --slug <slug> [--name <name>] [--workflow <slug>]
dits meta type list
```

Adds/lists work kinds. Default workflow: `default`.

### dits meta review-policy set

```
dits meta review-policy set <kind> <approvals>
```

Requires that many approvals (`dits work review-complete --verdict approve`) before items of a kind can be closed. `0` removes the requirement. See section 7.5 of the spec for what counts.

### dits meta workflow show / list

```
dits meta workflow show [slug]
dits meta workflow list
```

### Sharing changes to the settings

If the project has a server, it accepts changed settings only from its admins, whom whoever runs it names with `--admin`. `dits sync` signs and sends the change, and everyone else gets it when they sync. If the server refuses it, `dits sync` says why; the change then holds only on this machine, until an admin makes a later one. If two people change the settings at the same time, the change that reaches the server first stands.

---

## dits identity

### dits identity show

```
dits identity show
```

Displays your name, actor ID, public key, and node ID.

### dits identity name / list

```
dits identity name <name>
dits identity list
```

`name` chooses the name others can use for you: up to 40 letters, digits, `.`, `_` or `-`. Running it again changes it. Others get it once you and they have synced. `list` shows every name known here, with its actor ID.

Names are only a way to look actors up. Items and events keep the actor ID, and `--json` output gives IDs. Wherever a command takes an actor, a name (in any case), an actor ID or `me` works. If two actors chose the same name, the command asks for the ID.

---

## dits-server

```
dits-server [flags]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--addr` | `127.0.0.1:8484` | Listen address. The default serves only this machine. `:8484` serves every network the machine is on: then use a token too |
| `--db` | `dits-server.db` | SQLite database path |
| `--blobs` | `./blobs` | Blob storage directory |
| `--project` | (required) | Project key |
| `--admin` | (nobody) | Actor ID whose changes to the project settings (`dits meta`) the server accepts and passes on; `dits identity show` prints it. Repeat the flag for more |
| `--signature-mode` | `reject` | `reject` refuses a sync if any new event has a signature that can't be verified, `warn` only logs it, `ignore` doesn't check |
| `--token-file` | (none) | File holding an access token that clients must present. The `DITS_SERVER_TOKEN` environment variable works too. With neither, anyone who can reach the server can use it |

Open the server's address in a browser to see what is going on: see [Watching a project](watching.md).

The token is sent in plain text over `http://`. Put a TLS proxy in front of the server unless the network is trusted.

A sync can carry up to 64 MiB of JSON. It takes effect as a whole or not at all.

### Upgrading a server from before these defaults

1. Upgrade the server before its clients. Older clients work with a newer server, but newer clients can be refused leases by an older one.
2. If other machines use the server, start it with `--addr :8484`: it used to listen on every network by default.
3. Name who may change the project settings with `--admin`. Without it, changes made with `dits meta` no longer reach others.
4. If a project was made before events were signed, start the server with `--signature-mode warn`.

The first start converts the database, so keep a copy of it if you may want to go back.

Graceful shutdown on SIGINT/SIGTERM with 10-second drain timeout.
