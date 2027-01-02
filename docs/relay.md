# Relay

This document tells you how session branches reach the remote, and how to run the relay. The design is in [design.md](design.md), section 8.

## 1. What it does

The relay runs where the deploy keys are, as its own user. The gateway never holds a key. The relay pulls from the gateway: the gateway opens no connection to the relay.

| Step | What happens |
|---|---|
| 1 | A session saves. The gateway moves the branch in the project's cache and makes a `branch_updated` event. |
| 2 | The relay reads the event from the gateway's event stream. |
| 3 | The relay fetches the branch into its own quarantine repository. Git checks every object that it fetches. |
| 4 | The relay applies the gate rules of section 3. |
| 5 | The relay pushes the branch to the remote. It never forces a push. |
| 6 | The relay reports `branch_pushed` or `push_refused` to the gateway. |

The relay also syncs each project. It fetches the remote and pushes the base branch and the protected branches into the gateway's cache. New sessions then start from current code. A sync happens at start, every `syncEvery`, when a project is added, and when a session starts.

When the relay starts, or the gateway restarts, the relay looks at every session branch in each cache. It pushes each branch that the remote does not have. So no save is lost while the relay is down.

A branch that you delete on the remote stays deleted. The relay keeps the last commit of each branch that the remote had, in its quarantine repository. It does not push that commit again. A new commit on the branch is new work, so it brings the branch back. The gateway's cache keeps the branch in each case.

## 2. Run it

```bash
switchboard relay -config /etc/switchboard/relay.json
```

The relay writes JSON log lines to standard error. SIGTERM or SIGINT stops it.

With `-check`, the relay checks the config and exits. It does not start. Exit code 0 means the config is valid. Exit code 1 comes with one line for each problem. The check reads only the config file. The relay reads the secret file and the state folder at start. Then it runs git and ssh, and calls the gateway. See [gateway.md](gateway.md), section 2.1.

```bash
switchboard relay -config /etc/switchboard/relay.json -check
```

```json
{
  "gateway": "http://10.0.0.5:8412",
  "secretFile": "/run/secrets/switchboard-relay",
  "stateDir": "/var/lib/switchboard-relay",
  "sshCommand": "ssh -i /run/keys/deploy -o IdentitiesOnly=yes",
  "sshCommands": {"firmware": "ssh -i /run/keys/firmware -o IdentitiesOnly=yes"},
  "syncEvery": "5m"
}
```

| Field | Default | Meaning |
|---|---|---|
| `gateway` | Required | The address of the gateway's relay listener, `http` or `https` |
| `secretFile` | Required | An absolute path. The file holds the shared secret of the relay listener. |
| `stateDir` | Required | An absolute path. It holds one quarantine repository for each project. |
| `git` | `git` | The git executable |
| `sshCommand` | None | The ssh command for the remotes. Without it, ssh remotes do not work. |
| `sshCommands` | None | The ssh command of one project, for one deploy key for each repository |
| `deployKeys` | `false` | The relay makes a deploy key for each project. See section 5. |
| `baseBranches` | None | The base branch of one project for the `infra-path` rule. Without it, the relay uses the remote's default branch. See section 3. |
| `syncEvery` | 5m | The time between two syncs of every project |
| `maxCommits` | 1000 | The most new commits of one push. The relay refuses a push with more. |

The project's `repo` is the remote. The relay reads the projects from the gateway. A repo on the relay's host must be an absolute path outside `stateDir`. The relay ignores a project whose name or branch is not valid, and logs a warning. Each git command against a remote stops after one hour.

## 3. Gate rules

The relay checks each push in this order. The first rule that fails refuses the push.

| Rule | Refusal |
|---|---|
| Only branches under `refs/heads/` | `not-branch` |
| Not a protected branch. The base branch is always protected. | `protected` |
| No delete | `delete` |
| Only a fast-forward of the remote's branch | `non-fast-forward` |
| Only the branch of the policy: a valid branch under `agent/` | `wrong-branch` |
| No more new commits than `maxCommits` | `too-many-commits` |
| Only clean relative paths | `bad-path` |
| No change to the repository's own machinery: `.github/`, `.gitlab-ci.yml` and `.gitmodules`, in any letter case. No policy allows one. | `infra-path` |
| No path of a unit that the branch does not hold. See gateway.md, section 11. | `path-not-allowed` |
| No new or changed submodule commit (a gitlink) | `gitlink` |
| No new symbolic link that leaves the tree: an absolute target, a `..` part, or over 4096 bytes | `bad-symlink` |
| No blob over 1 MiB | `blob-too-large` |
| No blob that is a registered sample | `blob-is-sample` |

The relay applies the path and link rules to the change of the whole branch. It also applies them to the change of each new commit, against its parent. A commit that a later commit takes back is still in the history of the remote. A refusal of one commit starts with `commit <id>:`.

A merge commit is checked on the paths that differ from every parent. A path that is the same as in one parent comes from that parent. The relay checks that parent too, or the remote already has it. So a merge of the base branch passes, but a merge that changes a path itself is checked.

The relay also compares each path of the branch with the base branch, at the commit where the two parted. This tells the branch's own changes from the changes that a merge of the base brought:

| After a merge of the base into a branch that the remote has | Result |
|---|---|
| The path is as in the base | It passes, also in `.github/` or in a unit that the branch does not hold. |
| The base changed the path, and the merge kept another version | It counts as a change of the branch. Else its pull request would undo the base's change. |
| You changed the path on the remote's branch, and the base did not | It passes while it stays as you made it. |

For `infra-path`, the relay does not trust the base branch that the gateway names. It asks the remote for its default branch. When a project's `baseBranch` is another one, name it in `baseBranches` too:

```json
"baseBranches": {"firmware": "develop"}
```

Without this entry, the relay refuses the project's branches when the `.github/` of the two base branches differs. The refusal names both branches. An entry must not start with `agent/`, because sessions write those branches.

The policy names the branch that the relay asks about. The gateway gives a policy for any valid branch under `agent/` that is not protected. The gateway, not the gate, keeps a session on its own branch. It gives one writer to each branch, and the cache takes only fast-forwards.

A branch name that the gate does not accept is refused with `wrong-branch` before git runs. That report has no commit, so it answers every commit of the branch.

A refused push stays in the gateway's cache. The session's end path then parks the session, so the clone stays.

## 4. The gateway's relay API

The gateway serves this API on `relay.listen`. Every request needs the header `Authorization: Bearer <secret>`.

| Method and path | Use |
|---|---|
| `GET /v1/commands?after=N` | The commands of the outbox after the ID `N`. It waits up to 25 seconds for one. |
| `GET /v1/projects` | The projects whose kind uses the relay, each with its ID |
| `GET /v1/policy?project=P&branch=B` | The gate policy of a branch. HTTP 403 when no session may push it. |
| `POST /v1/reports` | A report: `synced`, `branch_pushed`, `push_refused`, `deploy_key`, `access_checked`, `key_rotation_failed` or `done` |
| `/v1/git/<project>/cache.git` | Git smart HTTP for the project's cache |

The package `internal/wire/relayapi` holds the types of this API. The relay imports no other part of the gateway.

The gateway keeps the relay's commands in an outbox, in its store. It writes each command in the same transaction as the change that causes it. Thus a restart of the gateway or of the relay loses no command.

| Command | Cause |
|---|---|
| `sync` | A new or changed project, or a new session that asks for a fetch |
| `push` | A new commit of a session branch |
| `access_check` | "Check access" on the project's page |
| `rotate_key` | "New key" on the project's page |

Each report names the command that it answers in `command`. The gateway removes the command from the outbox in the same transaction as the report's change. Some commands need no other report, for example a push of a branch with no new commit. These get a `done` report. A report without `command` is a sync or a push that no command asked for. When a project is removed, its commands go too.

The relay reads the commands in order. After a failed request, it reads the outbox again from its start. A lost report thus only repeats the work, and each command is safe to repeat.

A new session waits only for the `synced` report that answers its own `sync` command. An older report can come from a fetch that started before the remote moved. A `synced` report with `commit` reached the remote. One without `commit` failed, and its `detail` says why. The Projects page shows the time of the last good sync as Fetched. Its Relay column shows a failed sync, or the pushes that were refused since the last push of a branch. The gateway keeps this state and the last report on each branch in its store, so a restart keeps them. The gateway coalesces the requests of a project: the sessions that ask while one request waits share the next one.

At its start, and every `syncEvery`, the relay also syncs every project. It also looks at every session branch of the cache. It reports a branch that you deleted on the remote as `branch_pushed`, because its commit did reach the remote.

The cache refuses deletes and updates that are not fast-forwards, also from the relay.

Each git request of the relay to the cache has the header `X-Switchboard-Remote`. It holds the sha256 of the project's `repo` as the relay read it. The gateway compares it with the project's `repo` now. On a mismatch, it refuses a push to the cache with HTTP 409. Thus a sync that started before a change of the repo cannot fill the new cache.

When the owner changes a project, the gateway writes a `sync` command. The relay then reads the projects again and syncs the project. A new repo gets a new cache in the gateway (see [the gateway guide](gateway.md), section 5.1). The relay's fetch has `--prune`, so the quarantine repository drops the old remote's branches.

## 5. Deploy keys

With `deployKeys`, the relay makes one ed25519 key for each project. You then need no key in Nix or in sops.

1. The relay writes the key to `<stateDir>/keys/<id>`, mode 0600. The ID is the project's ID, which the gateway makes when it adds the project. The private key never leaves this folder.
2. The relay sends the public key to the gateway in a `deploy_key` report. The project's page shows it.
3. You add the public key to the repository's deploy keys, with write access.
4. "Check access" on the project's page writes an `access_check` command. The relay reads the remote's branches. Then it makes a dry-run push of an empty commit to `switchboard-access-check`. The remote checks the write access, but takes nothing.
5. The relay answers with `access_checked`: `ok`, `read_only` or `refused`, with the reason.

To replace a key, for example after a leak, use "New key" on the project's page. It writes a `rotate_key` command.

1. The relay deletes the project's key, then makes a new one.
2. It sends the new public key in a `deploy_key` report. The report's `command` is the ID of the request.
3. You replace the deploy key on the git host with the new key. The old key no longer works, so the relay cannot reach the remote until then.

When the relay makes no new key, it answers with `key_rotation_failed` and the reason. For example, `deployKeys` is off.

A project's key goes with `sshCommand`, which must then name no key. An entry in `sshCommands` still wins for its project. Each time the relay reads the projects, it deletes each key of a project that is gone. Remove the key from the repository too. A new project with the name of a removed one gets a new ID, and so a new key. A key that an older version named by the project's name gets the project's ID at the first read.

Back up the relay's state folder, because it holds the only copy of each key.

## 6. Not done yet

| Part | State |
|---|---|
| A token for pull requests | Not planned. Use the compare link on the Branches page, or the Actions template. |

The design had a push socket for each session, with a gate hook behind it (design.md, section 8.3). The pull relay took its place. A session cannot push: the relay fetches its branch and applies the gate rules of section 3. The policy of each branch holds the paths of the units that the branch holds.
