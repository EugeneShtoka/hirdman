# hirdman

The daily brief as a task board, served over HTTP. Each task has buttons that open an interactive
agent session on it ([Claude Code](https://claude.com/claude-code) by default), in the task's own project folder, to reply to
someone, act on the task or move its Jira ticket to QA. The session reports back to the board through its API.

One Go binary, standard library plus a TOML parser; the whole page is `index.html`, embedded at build time.

## How it works

- **Tasks** live in one JSON state file. Each belongs to an *area*: a project folder its sessions run in.
  Every change is also appended to a weekly history log (`log/<monday>.jsonl` next to the state file).
  The Digest tab shows, per task, what moved since you last marked it seen.
- **Buttons** (`reply`, `act`, `qa`) start the session agent (`[use]`) in that area's folder, in a new wezterm mux tab or window
  (or any terminal, see `HIRDMAN_TERMINAL`), with the task as JSON and the rule for that action.
- **The brief** runs on a schedule per area (`briefEvery`) or from the page: each of the area's `runs`, a prompt the
  agent runs in its folder, or the built-in roadmap run that keeps a task per next item of its roadmap files.
- **Watchers**, each optional:
  - Jira: reads the kith room where an area's Jira bot posts, notes each changed ticket on its task, and starts an
    `update` session when the line needs one (`[decisions]`).
  - GitHub: reads notifications through `gh`, links pull requests to their tasks, and settles a task once its
    pull requests are merged.
  - Triggers: a task can fire an action when a branch ships, a Jira status is reached, a time comes or an event is posted (OliveTin's AWS login, a keyring unlock).

## Requirements

- Go (the version in `go.mod`'s `toolchain` line, which `make` downloads)
- An agent CLI: [`claude`](https://claude.com/claude-code) on `PATH` by default, or another one described as a
  [CLI interface](#model-interfaces)
- wezterm, unless `HIRDMAN_TERMINAL` names another terminal
- Optional: `gh` (GitHub watcher), a kith MCP server (Jira watcher)

## Quick start

```sh
make build
./hirdman
```

Then open <http://localhost:8787> and add a project in the settings (⚙). `make run` does the same from source.

## Configuration

Settings live in `~/.config/hirdman/config.toml` (`HIRDMAN_CONFIG`); no file is an empty board. The page's settings
form edits the file and restarts the board. Each setting's env var, when set, wins over the file.

```toml
briefEvery = "6h"
githubPoll = "1m"

[mcp.kith]
command = "kith-mcp"

[mcp.atlassian]
url = "https://mcp.atlassian.com/v2/mcp"

[[areas]]
id = "work"
name = "Work"
dir = "~/dev/work"
mcp = ["kith", "atlassian"]

  [[areas.runs]]
  name = "brief"
  prompt = """Use the brief skill. This is a scheduled run and nobody is watching."""

  [[areas.feeds]]
  mcp = "kith"
  tool = "read_room"
  args = { room = "slack:T0000/D0000", limit = 50 }

[[areas]]
id = "kith"
dir = "~/dev/kith"
roadmap = ["planning/roadmap.md"]
```

An area: `id` (stored on its tasks), `name` (shown), `dir` (where its sessions and runs run), `roadmap` (globs of the
files the roadmap run reads; unset is `roadmap.md`, `TODO.md` and the like, `[]` none), `runs` (what its brief is:
each a `prompt`, or `builtin = "roadmap"`; unset is the roadmap run, `[]` no brief; a prompt's `agent` overrides the
area's `use.headless`), `mcp`, `feeds`, `briefEvery`, `issueUrl`, `prUrl`, `use` (the area's own `[use]` picks).

Agents are `[agents.<name>]` entries: a `model` on an `interface` (see [Model interfaces](#model-interfaces); unset is
`claude-code`, Claude Code), and for a CLI interface a `command` to run instead of its own. `[use]` picks one per job: `session` (the sessions the buttons open: code
investigation and implementation), `headless` (brief runs, a new task's prep, a Jira update's refresh of its task, the
triage of an untracked ticket) and `decide` (the light headless jobs: the decisions' `model` tier, the Jira check of a
closed task). Built in,
and what your own entries add to or override:

```toml
[agents.haiku]
model = "haiku"

[agents.opus]
model = "opus"

[use]
session = "opus"
headless = "opus"
decide = "haiku"
```

`[decisions]` are the questions the board decides on its own, each answered by a chain of tiers in turn (`by`) until one
is sure: `parse` (the board's own code), `model` (the `decide` agent, asked for a JSON answer with no tools; an answer
below 0.7 confidence counts as unsure) and `agent` (hand it to the full agent run). A tier that fails or is unsure
passes it on, and with none sure the board does what it did before the question existed. Each decision goes into the
task's history with its tier and why (a triage's, which has no task yet, into the board's log). The questions, and their chains unless you set your own:

```toml
[decisions]
update-needs-agent = { by = ["model", "agent"] } # a Jira feed line on a tracked task: a note only, or the update agent
close-on-merge = { by = ["parse", "model"] }     # merged pull requests: done, or still waiting for more than them
triage = { by = ["model", "agent"] }             # an untracked ticket in a feed: dropped, or the agent looks it up in Jira
```

### Model interfaces

An interface is how to run an agent or call a model, a TOML file. Built in (`interfaces/` in this repo): `claude-code` and `gemini`,
CLI interfaces, and three generic HTTP protocols: `openai-chat` (OpenAI Chat Completions, which most services and local
servers speak), `openai-responses` and `anthropic-messages`. Your own go in `interfaces/<name>.toml` next to `config.toml`: a service that speaks one of those
names it as its `protocol` and gives its `url`, and anything else describes its call in full. An interface's API key is
kept in the system keyring (Secret Service, `service hirdman provider <name>`), stored from the settings page's API keys,
never in a file. A decide agent on an interface takes the decisions' `model` tier from Haiku; a closed task's Jira check,
which needs tools, stays on Haiku.

```toml
# ~/.config/hirdman/interfaces/defapi.toml
protocol = "openai-chat"
url = "https://api.defapi.org/v1/chat/completions"
```

A full one, TypeSafe's [Jev](https://docs.typesafe.ai/models), a decision model that answers a choice with its confidence:

```toml
# ~/.config/hirdman/interfaces/typesafe.toml
url = "https://api.typesafe.ai/v1/systemone"
headers = { Authorization = "Bearer {key}" }   # {key}: the interface's key, from the keyring

[decide]
# A JSON template: {model}, {prompt} (the question as the model tier's prompt), {question} (the question alone),
# {options}, {criteria} (each option to null), {task} and {context} are JSON values.
body = '{"model": {model}, "state": {"task": {task}, "context": {context}}, "questions": {"q": {"type": "choice", "instructions": {question}, "criteria": {criteria}}}}'
# Paths into the reply: .key, [n] ([-1] is the last), [field=value] (the first item whose field is value).
answer = "answers.q.choice"         # the answer as such, and its confidence;
confidence = "answers.q.confidence"
# or text = "choices[0].message.content": a reply holding the JSON answer {prompt} asks for.
```

```toml
[agents.jev]
interface = "typesafe"
model = "jev-latest"

[use]
decide = "jev"
```

An answer below 0.7 confidence counts as unsure, as Haiku's does.

A CLI interface runs a `command` on argv templates: `[run]` for headless runs (which also answer decisions, with its
`noTools` flags), read as its `output` says (`text`, all it prints, or `stream-json`, Claude Code's result event), and
`[session]` for the sessions the buttons open, with `start` and `resume` flags for a new session id or a known one, and
optional Claude Code `hooks`. In an argv, `{model}`, `{mcp}`, `{onlyMcp}`, `{noTools}` and `{session}` alone stand for
those flag lists, or for nothing when they don't apply. [`interfaces/claude-code.toml`](interfaces/claude-code.toml) is
the full example; an agent CLI goes on it as an `interfaces/<name>.toml` of its own, and `[agents.<name>] interface =
"<name>"`. A CLI that reads its MCP servers from a file takes `{mcpFile}`, a file the board writes them to:
[`interfaces/gemini.toml`](interfaces/gemini.toml), Gemini CLI, built in, does. Only an interface with Claude Code's hooks gets the board's answered questions and remote-control links; any
session can still use the board's `ask_board` MCP tool.

`[mcp.<name>]` is an MCP server: a stdio `command` (with `args`), or an HTTP `url`. An area's `mcp` lists the servers its
agents (sessions, Jira updates, triage, its brief runs) get, and only those (`--mcp-config` with `--strict-mcp-config`);
unset leaves them the folder's own Claude config, `[]` gives none. A run's own `mcp` replaces its area's for that run.

An area's `feeds` are its issue updates: each calls `tool` of a stdio `[mcp]` server with `args`, every `jiraPoll`, and
takes the answer as `{"messages": [{"event_id", "body"}]}` (kith's `read_room`). The issue keys in each new message
(`keys`, a pattern; empty is `issueKey`) update the tasks that track them, or are triaged onto the board.

| Key | Env | Default | Meaning |
| --- | --- | --- | --- |
| | `HIRDMAN_ADDR` | `:8787` | Listen address (env only) |
| | `HIRDMAN_STATE` | `~/.local/state/hirdman/state.db` | State database (bbolt); logs live next to it. A new one imports the `state.json` beside it once, renaming that to `state.json.imported` (env only) |
| | `HIRDMAN_CONFIG` | `~/.config/hirdman/config.toml` | This file (env only) |
| `url` | `HIRDMAN_URL` | `http://localhost` + `HIRDMAN_ADDR` | How sessions reach the board |
| `terminal` | `HIRDMAN_TERMINAL` | wezterm mux | A terminal command the session is appended to, e.g. `kitty`, `alacritty -e` |
| `sessionIn` | `HIRDMAN_SESSION_IN` | `tab` | wezterm: a new `tab` in the last used window, or its own `window` |
| `briefEvery` | `HIRDMAN_BRIEF_EVERY` | off | Default brief interval for areas without `briefEvery` (a Go duration) |
| `jiraPoll` | `HIRDMAN_JIRA_POLL` | `2m` | How often to read each area's `feeds` |
| `githubPoll` | `HIRDMAN_GITHUB_POLL` | off | How often to read GitHub notifications |
| `issueKey` | `HIRDMAN_ISSUE_KEY` | `\b[A-Z][A-Z0-9]+-\d+\b` | Issue key pattern in the issue feeds and GitHub |
| `issueUrl`, `prUrl` | `HIRDMAN_ISSUE_URL`, `HIRDMAN_PR_URL` | none | Link bases for issue keys and `#PR` numbers on the page, for areas without their own; an area without `prUrl` first takes its folder's GitHub `origin` |
| `cleanMerged` | `HIRDMAN_CLEAN_MERGED` | off | `"1"`: a task done with a merged pull request closes its session and removes the worktree |
| `jiraUpdates` | `HIRDMAN_JIRA_UPDATES` | off | `"1"`: a session acting on a task with Jira keys moves them as the work goes: In Progress at the start, QA - Staging once on staging (see `jiraRule`) |
| `closedPath` | `HIRDMAN_CLOSED_PATH` | none | Where every done or dropped task is kept as a file readable outside the board, e.g. `~/notes/hirdman/{area}/{year}-{month}/{id}.md`. Placeholders: `{id}`, `{title}`, `{area}`, `{status}`, `{urgency}`, `{importance}`, `{source}`, `{who}`, and from when it closed `{date}`, `{year}`, `{month}`, `{day}`, `{week}` (its Monday). The file moves when one of them changes, and goes when the task reopens or is deleted |
| `closedTemplate` | `HIRDMAN_CLOSED_TEMPLATE` | built-in Markdown | A Go [text/template](https://pkg.go.dev/text/template) file a copy is written with. It gets the task (`.Title`, `.Status`, `.DoneAt`, `.Summary`, `.Jira`, `.Links`, `.History`...) and `join`; the built-in one is `closedFormat` in `main.go` |

The comment at the top of `main.go` documents each one in full.

## API

JSON over HTTP; a task update merges the fields it sends.

| Route | Does |
| --- | --- |
| `GET /api/state` | The board: brief, tasks, log, config |
| `GET /api/log` | History from the weekly logs |
| `PUT /api/seen` | Mark the Digest seen now |
| `PUT /api/tasks/{id}` | Create or update a task |
| `POST /api/tasks/{id}/notes` | Add a history entry (`actor`, `kind`, `text`) |
| `POST /api/tasks/{id}/files` | Attach files (multipart `file`) for the next session |
| `POST /api/tasks/{id}/act` | Start a session for an action |
| `POST /api/events/{name}` | Fire the triggers waiting for event `name` (e.g. `aws-login`) |
| `PUT /api/brief`, `POST /api/brief/run` | Write the brief, run it now |
| `GET`/`PUT /api/settings` | Read or save settings |

## Development

| Command | Does |
| --- | --- |
| `make test` | Tests with the race detector |
| `make lint` / `make fmt` | golangci-lint / gofmt |
| `make check` | Every CI gate, with CI's toolchain and pinned tools |
| `make hooks` | Enable the pre-commit and pre-push hooks |
| `make deploy` | Build and install to `~/.local/bin` (no gates) |
