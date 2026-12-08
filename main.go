// hirdman serves the daily brief as a task board and opens an interactive agent session
// (wezterm mux, remote control) on a task when a button is pressed (reply, act, qa). Drop is handled here.
// The agent runs as its interface describes: Claude Code by default (see Interface, spawnSession, runAgent).
//
// Config: HIRDMAN_CONFIG (~/.config/hirdman/config.toml), see Config: the MCP servers, [mcp.<name>] with "command" and
// "args" or "url", see MCPServer; the board's areas, [[areas]] with "id", "name", "dir", "roadmap", "mcp", "briefEvery", "pull",
// "issueUrl", "prUrl", "calendars", [areas.use], [[areas.runs]] and [[areas.feeds]], the board's areas and the folders their sessions
// run in; roadmap: the files the roadmap run reads, see defaultRoadmap; mcp: the [mcp] servers its agents get, and only
// those, unset is the folder's own; briefEvery: how often the area is briefed, a Go duration, default briefEvery, unset or
// 0 only by the board's button, see scheduleBrief; pull: how many open tasks the area keeps, the roadmap run adding new
// ones only up to it, default pull, unset no limit, see duePulls; issueUrl / prUrl: the area's link bases, default issueUrl / prUrl; prUrl
// first defaults to its folder's GitHub origin; use: the agents its jobs run on, over the board's [use]; runs: what its
// brief is, see Run; feeds: the MCP tools whose messages are its issue updates, see Feed; calendars: the Google calendars
// the sweep reads its meetings from, see Calendar. [agents.<name>] and [use]: the
// agents and which one each job runs on, see Agent and Use. [hosts.<name>]: terminal multiplexers sessions can run in,
// see Host. [decisions]: the tiers each question the board decides on its own goes through, see Chain and decide. And the board's settings, each of which its env var, set, wins
// over: briefEvery (HIRDMAN_BRIEF_EVERY), pull (HIRDMAN_PULL), jiraPoll (HIRDMAN_JIRA_POLL: how often feeds are read), githubPoll
// (HIRDMAN_GITHUB_POLL), issueKey (HIRDMAN_ISSUE_KEY),
// url (HIRDMAN_URL: how the agent reaches us),
// terminal (HIRDMAN_TERMINAL: where sessions open: unset or "wezterm" is the wezterm mux; a [hosts.<name>], see Host, such
// as "tmux"; else a command the session is appended to, run in the task's folder, e.g. "kitty", "alacritty -e" or
// "kitty @ launch --type=tab", whose sessions the board can't watch, type into or close),
// sessionIn (HIRDMAN_SESSION_IN: tab | window: a wezterm session's new tab in the window last used, or its own window),
// issueUrl / prUrl (HIRDMAN_ISSUE_URL / HIRDMAN_PR_URL: link bases for issue keys and #PR numbers in the page, for areas
// without their own), cleanMerged (HIRDMAN_CLEAN_MERGED: "1": a task moving to done with a merged pull request closes its
// session and removes the pull request's worktree, see cleanMerged; a pull request merging removes its worktree even
// while its task stays open, see pruneMerged), jiraUpdates (HIRDMAN_JIRA_UPDATES: "1": a session
// working on a task moves its Jira keys as the work goes, see jiraRule), closedPath (HIRDMAN_CLOSED_PATH: where each done or dropped
// task is copied as a file readable outside the board, ~/ allowed, with placeholders, see closedPath; unset is none),
// closedTemplate (HIRDMAN_CLOSED_TEMPLATE: a text/template file a copy is rendered with, unset is closedFormat; see writeClosed).
// Env only: HIRDMAN_ADDR (:8787), HIRDMAN_STATE (~/.local/state/hirdman/state.db: a bbolt database, see save; a new one
// imports the state.json beside it once).
// The page's settings form edits config.toml, see handleSaveSettings.
// Every history entry is also appended to log/<monday>.jsonl next to the state file, one file per week.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"

	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/BurntSushi/toml"
	bolt "go.etcd.io/bbolt"
)

//go:embed index.html
var indexHTML []byte

type Entry struct {
	At    time.Time `json:"at"`
	Actor string    `json:"actor"` // eugene | agent
	Kind  string    `json:"kind"`  // note | reply | clarify | act | drop | status | question | answer
	Text  string    `json:"text"`
	// Q numbers a question note, Q1, Q2 for the task's life, and names the one an answer note answers; see openQuestion.
	Q int `json:"q,omitempty"`
}

// LogEntry is one line of a week file: an entry and the task it belongs to (none for board-level).
type LogEntry struct {
	Entry
	Task  string `json:"task,omitempty"`
	Title string `json:"title,omitempty"`
	Area  string `json:"area,omitempty"` // the task's area when it was written
}

type Job struct {
	Action    string     `json:"action"`
	Status    string     `json:"status"` // running | ok | failed | stopped
	StartedAt time.Time  `json:"startedAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	Session   string     `json:"session,omitempty"`   // button jobs: the agent session's name, for remote control
	Pane      string     `json:"pane,omitempty"`      // button jobs: its session's id in its host, a wezterm pane id by default
	SessionID string     `json:"sessionId,omitempty"` // button jobs: the agent session's id, to resume it by; the task's next session resumes it too
	Remote    string     `json:"remote,omitempty"`    // button jobs: its remote-control session on claude.ai/code, reported by its hooks
	Retries   int        `json:"retries,omitempty"`   // how often the board resumed or continued the session, see maxRetries
	Rules     []string   `json:"rules,omitempty"`     // button jobs: the actions whose rules the session was given, so a press into it repeats none
	// Question is the AskUserQuestion input the session waits on Eugene to answer on the board, see handleAsk.
	Question json.RawMessage `json:"question,omitempty"`
}

type Task struct {
	ID         string              `json:"id"`
	Title      string              `json:"title"`
	Group      string              `json:"group"`            // waiting_on_you | ready | roadmap; urgency and status say what is urgent, later or waiting
	Status     string              `json:"status"`           // todo | doing | waiting | done | dropped
	Area       string              `json:"area,omitempty"`   // an id from config.toml's areas, required
	Source     string              `json:"source,omitempty"` // who maintains it: "" the brief | eugene | sweep (mail, calendar, personal chats) | roadmap (an area's roadmap files)
	Who        string              `json:"who,omitempty"`
	WaitingFor string              `json:"waitingFor,omitempty"` // what is owed between Eugene and who: a review, an email reply, a Jira answer, info
	Since      string              `json:"since,omitempty"`
	Order      int                 `json:"order,omitempty"`
	Summary    string              `json:"summary,omitempty"`    // the story: what was asked, by whom, what's known
	Next       string              `json:"next,omitempty"`       // what Eugene has to do next, in a line; empty when nothing
	Tags       []string            `json:"tags,omitempty"`       // Eugene's own labels, set on the board
	Urgency    string              `json:"urgency,omitempty"`    // high | medium | low, medium unless set
	Importance string              `json:"importance,omitempty"` // high | medium | low, medium unless set
	Jira       []string            `json:"jira,omitempty"`
	JiraStatus map[string]string   `json:"jiraStatus,omitempty"` // key -> Jira status name, written by the brief
	Links      []map[string]string `json:"links,omitempty"`      // {label, url}
	Thread     map[string]string   `json:"thread,omitempty"`     // where a reply goes: {room, reply_to, thread}
	Messages   []map[string]string `json:"messages,omitempty"`   // the story's messages: {label, room, event, url}, opened at url, else in kith
	Files      []string            `json:"files,omitempty"`      // Eugene's attachments: absolute paths under files/<id> next to the state file
	Triggers   []Trigger           `json:"triggers,omitempty"`   // what Eugene wants done once something happens, see fireTriggers
	Meeting    *Meeting            `json:"meeting,omitempty"`    // the calendar event it prepares for, on the Meetings tab
	DoneAt     *time.Time          `json:"doneAt,omitempty"`
	UpdatedAt  time.Time           `json:"updatedAt"`
	History    []Entry             `json:"history"`
	Job        *Job                `json:"job,omitempty"`
}

// Meeting is a calendar event, as the sweep writes it: when, the link to join, the brief written before it and the
// notes (summary, decisions) after. Its fields merge one by one, so writing the brief keeps the rest.
type Meeting struct {
	Start time.Time  `json:"start"`
	End   *time.Time `json:"end,omitempty"`
	URL   string     `json:"url,omitempty"`
	Brief string     `json:"brief,omitempty"`
	Notes string     `json:"notes,omitempty"`
}

// Trigger is a session Eugene sets up ahead: once a pull request the task links reaches branch On, one of the
// task's Jira keys reaches status JiraStatus, time At comes, or event Event is posted to /api/events (exactly one is set),
// a session starts on the task to do Do, once.
type Trigger struct {
	On         string     `json:"on,omitempty"` // a branch, e.g. development or main
	JiraStatus string     `json:"jiraStatus,omitempty"`
	At         *time.Time `json:"at,omitempty"`
	Event      string     `json:"event,omitempty"`   // e.g. aws-login, keyring-unlocked: something done elsewhere, see handleEvent
	Arrived    *time.Time `json:"arrived,omitempty"` // when Event came; it fires once the task is free
	Do         string     `json:"do"`
	Fired      *time.Time `json:"fired,omitempty"`
}

type State struct {
	Brief map[string]any   `json:"brief"`
	Tasks map[string]*Task `json:"tasks"`
	// Log is board-level activity (Jira triage, scheduled briefs), newest last, capped at logCap.
	Log []Entry `json:"log,omitempty"`
	// JiraSeen is, per issue feed (Feed.id), the event ids of its last read; a feed with none yet sets a baseline.
	JiraSeen map[string][]string `json:"jiraSeenIn,omitempty"`
	// GitHubSince is the newest GitHub notification's updated_at seen; empty until the first poll sets a baseline.
	GitHubSince string `json:"githubSince,omitempty"`
	// GitHubOwnSince is the newest of the gh user's own GitHub events seen; empty until the first poll sets a baseline.
	GitHubOwnSince string `json:"githubOwnSince,omitempty"`
	// Briefs is, per area id, its last brief run.
	Briefs map[string]*Job `json:"briefs,omitempty"`
	// SeenAt is when Eugene last marked the Digest tab seen; the tab shows what moved on the tasks since.
	SeenAt time.Time `json:"seenAt,omitzero"`
}

const logCap = 200

type Board struct {
	mu       sync.Mutex
	path     string
	logDir   string
	st       State
	db       *bolt.DB           // the state at path, opened by store
	saved    map[string][]byte  // task id -> the JSON last saved, so save writes only the tasks that changed
	rest     []byte             // the rest of the state as last saved
	closed   string             // HIRDMAN_CLOSED_PATH: where a closed task is copied, see closedPath; empty is off
	copyTmpl *template.Template // HIRDMAN_CLOSED_TEMPLATE's, or closedFormat: what a copy says
	home     string
	terminal []string // HIRDMAN_TERMINAL: a [hosts] name, or a command line; empty is the wezterm mux
	window   bool     // wezterm: a session gets its own window, not a tab
	selfURL  string
	triage   chan struct{}        // one Jira triage at a time
	prepping sync.Mutex           // one task preprocessing at a time, see prep
	wake     chan struct{}        // nudges scheduleBrief out of its sleep
	rerun    map[string]bool      // area ids to brief now: the board's button, or a brief that ran while kith was down
	pulls    map[string]*Job      // per area id, its last pull run, see startPull
	ghETag   string               // pollGitHub's own: the ETag of its last notifications answer
	ghOwn    string               // pollOwn's own: the ETag of its last events answer
	ghLogin  string               // the gh user, read once by pollOwn
	clean    bool                 // HIRDMAN_CLEAN_MERGED
	jira     bool                 // HIRDMAN_JIRA_UPDATES
	areas    []Area               // config.toml's, parsed
	conf     Config               // config.toml as read, which the settings page edits
	confPath string               // HIRDMAN_CONFIG
	ifaces   map[string]Interface // the interfaces, built in and the user's, see loadInterfaces
	env      map[string]string    // the service's env, before config.toml; a setting it has wins over the file
	restart  chan struct{}        // a saved setting: main restarts the board to apply it

	asks map[string]chan map[string]string // task id -> its session's waiting question, which takes Eugene's answers
}

// areaRe keeps an area id a plain lowercase name.
var areaRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// Area is one area of the board: its id (what a task stores), the name the page shows, the folder its sessions run in,
// the globs, relative to that folder, of the files the roadmap run reads for its next items, the runs its brief is, the
// MCP servers its agents get (nil: the folder's own), the feeds of its issue updates, and how often it is briefed.
type Area struct {
	ID         string        `json:"id" toml:"id"`
	Name       string        `json:"name" toml:"name,omitempty"`
	Dir        string        `json:"dir" toml:"dir"`
	Roadmap    []string      `json:"roadmap" toml:"roadmap"`
	Runs       []Run         `json:"runs" toml:"runs"`
	MCP        []string      `json:"mcp" toml:"mcp"`
	Feeds      []Feed        `json:"feeds,omitempty" toml:"feeds,omitempty"`
	BriefEvery string        `json:"briefEvery,omitempty" toml:"briefEvery,omitempty"`
	Pull       string        `json:"pull,omitempty" toml:"pull,omitempty"`
	IssueURL   string        `json:"issueUrl,omitempty" toml:"issueUrl,omitempty"`
	PRURL      string        `json:"prUrl,omitempty" toml:"prUrl,omitempty"`
	Use        Use           `json:"use,omitzero" toml:"use,omitempty"`
	Calendars  []Calendar    `json:"calendars,omitempty" toml:"calendars,omitempty"`
	every      time.Duration // BriefEvery, parsed; 0 is never on schedule
	pull       *int          // Pull, parsed; nil is no limit
}

// Calendar is one Google calendar an area's meetings come from: the account it's on and its name there, e.g.
// {account = "e.shtoka@gmail.com", name = "Professional"}; the board only passes it on to the sweep.
type Calendar struct {
	Account string `json:"account" toml:"account"`
	Name    string `json:"name" toml:"name"`
}

// Run is one agent run of an area's brief: Prompt, run in the area's folder, or the built-in "roadmap" run, which keeps a
// task per next item of the area's roadmap files. Name is what the board's log calls it. Agent, set, is the agent a prompt
// runs on, over the area's use.headless. MCP, set, is the servers a prompt run gets instead of its area's; the roadmap run,
// shared by the areas due together, gets the board's folder's own.
type Run struct {
	Name    string   `json:"name,omitempty" toml:"name,omitempty"`
	Prompt  string   `json:"prompt,omitempty" toml:"prompt,omitempty"`
	Builtin string   `json:"builtin,omitempty" toml:"builtin,omitempty"`
	Agent   string   `json:"agent,omitempty" toml:"agent,omitempty"`
	MCP     []string `json:"mcp" toml:"mcp"`
}

// Feed is one of an area's issue feeds: Tool of the [mcp] server MCP, called with Args, which answers
// {"messages": [{"event_id", "body"}]}. The issue keys (Keys, a pattern; empty is issueKey) in each new message are an update
// to the tasks that track them, or, untracked, one to triage; see watchFeed.
type Feed struct {
	MCP  string         `json:"mcp" toml:"mcp"`
	Tool string         `json:"tool" toml:"tool"`
	Args map[string]any `json:"args,omitempty" toml:"args,omitempty"`
	Keys string         `json:"keys,omitempty" toml:"keys,omitempty"`
}

// id names f in the state's seen events: its server, tool and args (fmt sorts the keys).
func (f *Feed) id() string {
	return f.MCP + " " + f.Tool + " " + fmt.Sprint(f.Args)
}

// MCPServer is one [mcp.<name>] server: a stdio Command with its Args, or a streamable HTTP URL. The board calls stdio ones
// itself (feeds); agents get either kind.
type MCPServer struct {
	Command string   `toml:"command,omitempty"`
	Args    []string `toml:"args,omitempty"`
	URL     string   `toml:"url,omitempty"`
}

// mcpFlags are the agent's flags that give it exactly the [mcp] servers names lists, nil being the folder's own config,
// and to a session the board's own server too (handleMCP), as hirdman.
func (b *Board) mcpFlags(names []string, session bool) mcpSet {
	if names == nil && !session {
		return mcpSet{}
	}
	type server struct {
		Type    string   `json:"type"`
		Command string   `json:"command,omitempty"`
		Args    []string `json:"args,omitempty"`
		URL     string   `json:"url,omitempty"`
	}
	servers := map[string]server{}
	for _, n := range names {
		if s := b.conf.MCP[n]; s.URL != "" {
			servers[n] = server{Type: "http", URL: s.URL}
		} else {
			servers[n] = server{Type: "stdio", Command: s.Command, Args: s.Args}
		}
	}
	if session {
		servers["hirdman"] = server{Type: "http", URL: b.selfURL + "/mcp"}
	}
	data, _ := json.Marshal(struct { //nolint:errchkjson // strings only
		Servers map[string]server `json:"mcpServers"`
	}{servers})
	return mcpSet{config: string(data), only: names != nil}
}

// mcpSet is the MCP servers a job gets: config, their {"mcpServers": ...} JSON, "" for none to pass; only, that they are
// all it gets, not its folder's own as well.
type mcpSet struct {
	config string
	only   bool
}

// mcpFile is the {mcpFile} of interface i's mcp flags: config in a file next to the state file, named by its hash, for
// a CLI that reads its MCP servers from a file (Gemini CLI's settings), not a flag; "" when i takes no file.
func (b *Board) mcpFile(i *Interface, config string) (string, error) {
	if config == "" || !slices.ContainsFunc(i.MCP, func(f string) bool { return strings.Contains(f, "{mcpFile}") }) {
		return "", nil
	}
	sum := sha256.Sum256([]byte(config))
	dir := filepath.Join(filepath.Dir(b.path), "mcp")
	path := filepath.Join(dir, hex.EncodeToString(sum[:8])+".json")
	if _, err := os.Stat(path); err == nil {
		return path, nil // same name, same servers; a session may be reading it
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("mcpFile: %w", err)
	}
	f, err := os.CreateTemp(dir, "*.tmp")
	if err != nil {
		return "", fmt.Errorf("mcpFile: %w", err)
	}
	_, err = f.WriteString(config)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("mcpFile: %w", err)
	}
	return path, nil
}

// mcpFor is mcpFlags for the area id's servers.
func (b *Board) mcpFor(area string, session bool) mcpSet {
	var names []string
	if i := slices.IndexFunc(b.areas, func(a Area) bool { return a.ID == area }); i >= 0 {
		names = b.areas[i].MCP
	}
	return b.mcpFlags(names, session)
}

// Agent is one [agents.<name>]: Model (empty is its interface's own default) on Interface, one of the board's interfaces
// (see Interface; empty is claude-code); Command, for a CLI interface, runs instead of the interface's own.
type Agent struct {
	Command   string `toml:"command,omitempty"`
	Model     string `toml:"model,omitempty"`
	Interface string `toml:"interface,omitempty"`
}

// Interface is one way to run an agent or call a model, a TOML file: the built-in ones (interfaces/: claude-code and
// the generic HTTP protocols), and the user's, interfaces/<name>.toml next to config.toml, each over the built-in one
// its Protocol names, if any. A CLI interface runs Command (see cliArgv for its argvs and their flags): Run, a headless
// run, read by Output ("stream-json", Claude Code's result event, or "text", all it prints), which also answers
// decisions with NoTools; Session, an interactive one. An HTTP interface only decides: URL is POSTed with Headers,
// where {key} is the interface's API key, from the keyring (see keyringKey). Decide is how a decision goes: Body, a
// JSON template whose {model}, {prompt} (the question as the model tier's prompt), {question} (the question alone),
// {options}, {criteria} (each option to null), {task} and {context} are JSON values; then either Text, the path (see
// jsonPath) to a reply holding the JSON answer the prompt asks for, or Answer and Confidence, the paths to an answer
// the model gives as such.
type Interface struct {
	Protocol string            `toml:"protocol"`
	URL      string            `toml:"url"`
	Headers  map[string]string `toml:"headers"`
	Decide   struct {
		Body       string `toml:"body"`
		Text       string `toml:"text"`
		Answer     string `toml:"answer"`
		Confidence string `toml:"confidence"`
	} `toml:"decide"`
	Command string   `toml:"command"`
	Model   []string `toml:"model"`
	MCP     []string `toml:"mcp"`
	OnlyMCP []string `toml:"onlyMcp"`
	NoTools []string `toml:"noTools"`
	Run     struct {
		Argv   []string `toml:"argv"`
		Output string   `toml:"output"`
	} `toml:"run"`
	Session struct {
		Argv      []string `toml:"argv"`
		Start     []string `toml:"start"`
		Resume    []string `toml:"resume"`
		Hooks     string   `toml:"hooks"`
		RemoteEnv string   `toml:"remoteEnv"`
	} `toml:"session"`
}

// does reports whether i can do job: "session", "headless" or "decide".
func (i *Interface) does(job string) bool {
	switch job {
	case "session":
		return len(i.Session.Argv) > 0
	case "headless":
		return len(i.Run.Argv) > 0
	}
	return i.URL != "" || len(i.Run.Argv) > 0
}

// fragments are the argv elements that stand for a list of flags, or for nothing when it doesn't apply.
var fragments = []string{"{model}", "{mcp}", "{onlyMcp}", "{noTools}", "{session}"}

// cliArgv is CLI interface i's argv tmpl for agent ag with MCP servers mcp: an element of fragments is its flags from on,
// or nothing when on has none for it; vars ("{x}", value, ...), with {command}, {model} and {mcpConfig} (and from the
// caller {mcpFile}, see mcpFile), are replaced within every other element and within the flags.
func (i *Interface) cliArgv(tmpl []string, ag *Agent, mcp mcpSet, on map[string][]string, vars ...string) []string {
	on = maps.Clone(on)
	if on == nil {
		on = map[string][]string{}
	}
	if ag.Model != "" {
		on["{model}"] = i.Model
	}
	if mcp.config != "" {
		on["{mcp}"] = i.MCP
	}
	if mcp.only {
		on["{onlyMcp}"] = i.OnlyMCP
	}
	vars = append(vars, "{command}", cmp.Or(ag.Command, i.Command), "{model}", ag.Model, "{mcpConfig}", mcp.config)
	var argv []string
	for _, a := range tmpl {
		if f, ok := on[a]; ok {
			argv = append(argv, expand(f, vars...)...)
		} else if !slices.Contains(fragments, a) {
			argv = append(argv, expand([]string{a}, vars...)...)
		}
	}
	return argv
}

// iface is agent ag's interface: the board's, else a built-in one (a board the tests make has none of its own).
func (b *Board) iface(ag *Agent) (*Interface, error) {
	name := cmp.Or(ag.Interface, "claude-code")
	i, ok := b.ifaces[name]
	if !ok {
		i, ok = builtins()[name]
	}
	if !ok {
		return nil, fmt.Errorf("iface: no interface %q", name)
	}
	return &i, nil
}

// builtins is the built-in interfaces; TestLoadInterfaces keeps them parsing.
var builtins = sync.OnceValue(func() map[string]Interface {
	ifaces, _ := loadInterfaces("")
	return ifaces
})

//go:embed interfaces/*.toml
var builtinInterfaces embed.FS

// keyed reports whether i sends an API key.
func (i *Interface) keyed() bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(i.Headers)), func(h string) bool { return strings.Contains(h, "{key}") })
}

// loadInterfaces reads the built-in interfaces, then the user's in dir ("" for none), each over the built-in one its protocol names.
func loadInterfaces(dir string) (map[string]Interface, error) {
	builtin, ifaces := map[string]Interface{}, map[string]Interface{}
	files, _ := fs.Glob(builtinInterfaces, "interfaces/*.toml") // the pattern is fixed
	var user []string
	if dir != "" {
		user, _ = filepath.Glob(filepath.Join(dir, "*.toml")) // the only error is a bad pattern
	}
	for n, f := range slices.Concat(files, user) {
		read := os.ReadFile
		if n < len(files) {
			read = builtinInterfaces.ReadFile
		}
		data, err := read(f)
		if err != nil {
			return nil, fmt.Errorf("loadInterfaces: %w", err)
		}
		i, err := parseInterface(string(data), builtin)
		if err != nil {
			return nil, fmt.Errorf("loadInterfaces: %s: %w", f, err)
		}
		name := strings.TrimSuffix(filepath.Base(f), ".toml")
		if n < len(files) {
			builtin[name] = i
		}
		ifaces[name] = i
	}
	return ifaces, nil
}

// parseInterface reads one interface file, over the one of builtin its protocol names.
func parseInterface(data string, builtin map[string]Interface) (Interface, error) {
	var i Interface
	if _, err := toml.Decode(data, &i); err != nil {
		return i, fmt.Errorf("parseInterface: %w", err)
	}
	if i.Protocol != "" {
		base, ok := builtin[i.Protocol]
		if !ok {
			return i, fmt.Errorf("no built-in protocol %q", i.Protocol)
		}
		i, i.Headers = base, maps.Clone(base.Headers)
	}
	md, err := toml.Decode(data, &i)
	switch {
	case err != nil:
		return i, fmt.Errorf("parseInterface: %w", err)
	case len(md.Undecoded()) > 0:
		return i, fmt.Errorf("unknown key %s", md.Undecoded()[0])
	case (i.URL == "") == (i.Command == ""):
		return i, errors.New("want a url (an HTTP interface) or a command (a CLI one)")
	case i.URL != "" && (i.Decide.Body == "" || (i.Decide.Text == "") == (i.Decide.Answer == "")):
		return i, errors.New("want a decide body, and its text or answer path")
	case i.Command != "" && !i.does("headless") && !i.does("session"):
		return i, errors.New("want a run or a session argv")
	case i.does("headless") && i.Run.Output != "stream-json" && i.Run.Output != "text":
		return i, fmt.Errorf("run output %q, want stream-json or text", i.Run.Output)
	case !envRe.MatchString(i.Session.RemoteEnv):
		return i, fmt.Errorf("session remoteEnv %q: want an env var name", i.Session.RemoteEnv)
	}
	return i, nil
}

// envRe is an env var name, or none.
var envRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)?$`)

// keyringKey is interface name's API key, from the Secret Service keyring (service hirdman, provider name).
func keyringKey(name string) (string, error) {
	key, err := runCmd([]string{"secret-tool", "lookup", "service", "hirdman", "provider", name})
	if err != nil || key == "" {
		return "", fmt.Errorf("keyringKey: no key for %s in the keyring; store it on the settings page", name)
	}
	return key, nil
}

// handleKey stores the API key sent ({"key": ...}) for interface {name} in the keyring; it is never sent back.
func (b *Board) handleKey(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if i, ok := b.ifaces[name]; !ok || !i.keyed() {
		writeJSON(w, 404, map[string]string{"error": "no interface " + name + " that takes a key"})
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Key) == "" {
		writeJSON(w, 400, map[string]string{"error": "want {\"key\": ...}"})
		return
	}
	//nolint:gosec // name is one of the board's interfaces
	cmd := exec.CommandContext(r.Context(), "secret-tool", "store", "--label", "hirdman: "+name, "service", "hirdman", "provider", name)
	cmd.Stdin = strings.NewReader(strings.TrimSpace(body.Key))
	if out, err := cmd.CombinedOutput(); err != nil {
		writeJSON(w, 500, map[string]string{"error": fmt.Sprintf("handleKey: %v: %s", err, out)})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Host is one [hosts.<name>]: a terminal multiplexer interactive sessions run in, by its commands, each an argv whose
// {dir}, {name}, {id} and {text} are replaced (keep {text} a whole argument: it is Eugene's words). Spawn, with the
// session's argv appended, starts a session named {name} in folder {dir} and prints its id, none being {name}; Alive
// exits 0 while session {id} runs; Send, one command after another, types {text} into it and submits it; Kill ends it;
// Attach, optional, is the command line the board shows for attaching to it, from here or over ssh. Sessions outlive a
// board restart only when the multiplexer's server runs outside the board's service.
type Host struct {
	Spawn  []string   `toml:"spawn"`
	Alive  []string   `toml:"alive"`
	Send   [][]string `toml:"send"`
	Kill   []string   `toml:"kill"`
	Attach string     `toml:"attach,omitempty"`
}

// defaultHosts are what config.toml's own [hosts] add to and override; wezterm, the default, is built in (see spawnSession).
var defaultHosts = map[string]Host{"tmux": {
	Spawn: []string{"tmux", "new-session", "-d", "-P", "-F", "#{session_name}", "-s", "{name}", "-c", "{dir}", "--"},
	Alive: []string{"tmux", "has-session", "-t", "={id}"},
	// A bracketed paste, so a line break in it doesn't submit early.
	Send: [][]string{{"tmux", "set-buffer", "-b", "hirdman", "--", "{text}"}, {"tmux", "paste-buffer", "-p", "-d", "-b", "hirdman", "-t", "={id}:"},
		{"tmux", "send-keys", "-t", "={id}:", "Enter"}},
	Kill:   []string{"tmux", "kill-session", "-t", "={id}"},
	Attach: "tmux attach -t ={id}",
}}

// complete reports whether h has every command the board runs.
func (h *Host) complete() bool {
	return len(h.Spawn) > 0 && len(h.Alive) > 0 && len(h.Send) > 0 && len(h.Kill) > 0 &&
		!slices.ContainsFunc(h.Send, func(c []string) bool { return len(c) == 0 })
}

// spawn starts session (an argv) as name in dir and returns its id.
func (h *Host) spawn(dir, name string, session []string) (string, error) {
	id, err := runCmd(slices.Concat(expand(h.Spawn, "{dir}", dir, "{name}", name), session))
	if err != nil {
		return "", err
	}
	return cmp.Or(id, name), nil
}

// expand is argv with each of vars' keys ("{dir}", value, ...) replaced by its value.
func expand(argv []string, vars ...string) []string {
	r, out := strings.NewReplacer(vars...), make([]string, len(argv))
	for i, a := range argv {
		out[i] = r.Replace(a)
	}
	return out
}

// host is the [hosts] entry terminal names, when it names one rather than being a command line; wezterm is none.
func (b *Board) host() (string, Host, bool) {
	if len(b.terminal) != 1 {
		return "", Host{}, false
	}
	name := b.terminal[0]
	h, ok := b.conf.Hosts[name]
	if !ok {
		h, ok = defaultHosts[name]
	}
	return name, h, ok
}

// Use names, from [agents], the agent each job runs on: Session, the session a button opens (code investigation and
// implementation); Headless, a brief's runs, a new task's prep, a Jira update's refresh of its task and a Jira triage the
// model tier passed on; Decide, the light headless jobs: the model tier of decide and the Jira check of a closed task. An area's empty one is the
// board's, and the board's is defaultUse's.
type Use struct {
	Session  string `json:"session,omitempty" toml:"session,omitempty"`
	Headless string `json:"headless,omitempty" toml:"headless,omitempty"`
	Decide   string `json:"decide,omitempty" toml:"decide,omitempty"`
}

// defaultAgents and defaultUse are what config.toml's own [agents] and [use] add to and override: Haiku for the light jobs,
// Opus for code.
var (
	defaultAgents = map[string]Agent{"haiku": {Model: "haiku"}, "opus": {Model: "opus"}}
	defaultUse    = Use{Session: "opus", Headless: "opus", Decide: "haiku"}
)

// pick is u's agent for job: "session", "headless" or "decide".
func (u Use) pick(job string) string {
	switch job {
	case "session":
		return u.Session
	case "headless":
		return u.Headless
	}
	return u.Decide
}

// agentFor is the agent job runs on in area (an id, "" for none): run's own (a brief run's agent), else the area's use, else
// the board's.
func (b *Board) agentFor(job, area, run string) Agent {
	if i := slices.IndexFunc(b.areas, func(a Area) bool { return a.ID == area }); i >= 0 {
		run = cmp.Or(run, b.areas[i].Use.pick(job))
	}
	name := cmp.Or(run, b.conf.Use.pick(job), defaultUse.pick(job))
	if a, ok := b.conf.Agents[name]; ok {
		return a
	}
	return defaultAgents[name]
}

// Chain is one [decisions] entry: the tiers that answer the question in turn, each until one is sure; see decide.
type Chain struct {
	By []string `toml:"by"`
}

// defaultDecisions are what config.toml's own [decisions] override, question by question.
var defaultDecisions = map[string]Chain{"update-needs-agent": {By: []string{"model", "agent"}}, "close-on-merge": {By: []string{"parse", "model"}},
	"triage": {By: []string{"model", "agent"}}}

// chain is the tiers that answer question q.
func (b *Board) chain(q string) []string {
	if c, ok := b.conf.Decisions[q]; ok {
		return c.By
	}
	return defaultDecisions[q].By
}

// badRun says r is neither a prompt nor the roadmap run.
func badRun(r Run) bool { //nolint:gocritic // slices.IndexFunc hands it by value
	return (r.Prompt == "") == (r.Builtin == "") || r.Builtin != "" && r.Builtin != "roadmap"
}

// defaultRuns is an area's brief when config.toml gives it no runs: its roadmap files; runs = [] is no brief.
var defaultRuns = []Run{{Builtin: "roadmap"}}

// defaultRoadmap is an area's roadmap when config.toml gives it none; roadmap = [] reads no files.
var defaultRoadmap = []string{"roadmap.md", "ROADMAP.md", "roadmap.txt", "plan.md", "PLAN.md", "plan.txt", "todo.md", "TODO.md", "todo.txt"}

// roadmapFiles is the files a's roadmap globs match, each once.
func (a *Area) roadmapFiles() []string {
	var files []string
	for _, g := range a.Roadmap {
		matches, _ := filepath.Glob(filepath.Join(a.Dir, g)) // the only error is a bad pattern, which matches nothing
		for _, f := range matches {
			if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() && !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
	}
	return files
}

// parseAreas checks config.toml's areas, each with its folder, and fills in their defaults. A missing name is the id; a dir
// of "~" or "~/..." is at home.
func (b *Board) parseAreas(conf []Area) ([]Area, error) {
	areas := slices.Clone(conf)
	seen := map[string]bool{}
	for i := range areas {
		a := &areas[i]
		if !areaRe.MatchString(a.ID) || seen[a.ID] {
			return nil, fmt.Errorf("parseAreas: id %q: want a unique lowercase folder-like name", a.ID)
		}
		if a.Dir == "" {
			return nil, fmt.Errorf("parseAreas: %s: no dir", a.ID)
		}
		seen[a.ID] = true
		a.Name = cmp.Or(a.Name, a.ID)
		a.IssueURL = cmp.Or(a.IssueURL, os.Getenv("HIRDMAN_ISSUE_URL"))
		if a.Roadmap == nil {
			a.Roadmap = defaultRoadmap
		}
		if a.Runs == nil {
			a.Runs = defaultRuns
		}
		if i := slices.IndexFunc(a.Runs, badRun); i >= 0 {
			return nil, fmt.Errorf("parseAreas: %s: run %d: want a prompt or builtin = \"roadmap\"", a.ID, i+1)
		}
		if every := cmp.Or(a.BriefEvery, os.Getenv("HIRDMAN_BRIEF_EVERY")); every != "" {
			var err error
			if a.every, err = time.ParseDuration(every); err != nil {
				return nil, fmt.Errorf("parseAreas: %s: briefEvery: %w", a.ID, err)
			}
		}
		var err error
		if a.pull, err = parsePull(cmp.Or(a.Pull, os.Getenv("HIRDMAN_PULL"))); err != nil {
			return nil, fmt.Errorf("parseAreas: %s: %w", a.ID, err)
		}
		if a.Dir == "~" || strings.HasPrefix(a.Dir, "~/") {
			a.Dir = filepath.Join(b.home, a.Dir[1:])
		}
		// Its own repository before the board's: HIRDMAN_PR_URL is one repository's, and a #number elsewhere is another's.
		if a.PRURL == "" {
			a.PRURL = cmp.Or(repoPulls(a.Dir), os.Getenv("HIRDMAN_PR_URL"))
		}
	}
	return areas, nil
}

// parsePull is a pull setting, a count of tasks; "" is no limit, nil.
func parsePull(v string) (*int, error) {
	if v == "" {
		return nil, nil //nolint:nilnil // no limit is not an error
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return nil, fmt.Errorf("pull: %q, want a count of tasks", v)
	}
	return &n, nil
}

// ghRemoteRe is a GitHub remote's owner/repo: git@github.com:o/r.git, https://github.com/o/r, ssh://git@github.com/o/r.git.
var ghRemoteRe = regexp.MustCompile(`github\.com[:/]([^/\s]+/[^/\s]+?)(?:\.git)?/?$`)

// repoPulls is the pull request link base of dir's origin when that is on GitHub, else "" (no repository, no origin, elsewhere).
func repoPulls(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin") //nolint:gosec // argv, no shell; the area's own folder
	// Without an inherited GIT_DIR (a git hook's), which would answer for that repository instead of dir's.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "GIT_") })
	out, err := cmd.Output()
	if m := ghRemoteRe.FindSubmatch(bytes.TrimSpace(out)); err == nil && m != nil {
		return "https://github.com/" + string(m[1]) + "/pull/"
	}
	return ""
}

// dirFor is the folder a session on t runs in: its area's; an unknown area or a missing folder is an error.
func (b *Board) dirFor(t *Task) (string, error) {
	i := slices.IndexFunc(b.areas, func(a Area) bool { return a.ID == t.Area })
	if i < 0 {
		return "", fmt.Errorf("dirFor: no area %q in config.toml", t.Area)
	}
	if fi, err := os.Stat(b.areas[i].Dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("dirFor: area %s: %s is not a folder", t.Area, b.areas[i].Dir)
	}
	return b.areas[i].Dir, nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// The state's bbolt buckets: tasks holds each task's JSON by its id, board the rest of the state under restKey.
var tasksBucket, restBucket, restKey = []byte("tasks"), []byte("board"), []byte("state")

// store is the state's database at path, opened on first use; callers hold mu, or own b before it serves.
func (b *Board) store() (*bolt.DB, error) {
	if b.db != nil {
		return b.db, nil
	}
	// The timeout makes a second board on the same state fail rather than wait on its lock.
	db, err := bolt.Open(b.path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, errTasks := tx.CreateBucketIfNotExists(tasksBucket)
		_, errRest := tx.CreateBucketIfNotExists(restBucket)
		return errors.Join(errTasks, errRest)
	}); err != nil {
		return nil, fmt.Errorf("store: %w", errors.Join(err, db.Close()))
	}
	b.db = db
	return db, nil
}

func (b *Board) load() error {
	b.st = State{Brief: map[string]any{}, Tasks: map[string]*Task{}, JiraSeen: map[string][]string{}}
	b.saved, b.rest = map[string][]byte{}, nil
	if err := b.read(); err != nil {
		return fmt.Errorf("load: %w", err)
	}
	legacy, err := b.readLegacy()
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	// A task's area is required; ones from before that are work. The gone groups load as what replaced them.
	for _, t := range b.st.Tasks {
		t.Area = cmp.Or(t.Area, "work")
		if t.Job != nil {
			t.Job.Question = nil // its hook's request ended with the last run, and the session asks in its terminal
		}
		switch t.Group {
		case "urgent":
			t.Urgency = cmp.Or(t.Urgency, "high")
		case "later":
			t.Urgency = cmp.Or(t.Urgency, "low")
		case "waiting_on_others":
			if t.Status == "todo" || t.Status == "doing" {
				t.Status = "waiting"
			}
		}
		if goneGroups[t.Group] != "" {
			t.Group = ""
		}
		defaultLevels(t)
		if _, err := os.Stat(closedPath(b.closed, t)); b.closed != "" && isClosed(t) && os.IsNotExist(err) {
			b.writeClosed(nil, t) // a task closed before HIRDMAN_CLOSED_PATH was set or changed, or whose copy was removed
		}
	}
	if legacy != "" {
		if err := b.save(); err != nil {
			return fmt.Errorf("load: %w", err)
		}
		if err := os.Rename(legacy, legacy+".imported"); err != nil {
			return fmt.Errorf("load: %w", err)
		}
		log.Printf("imported %s into %s", legacy, b.path)
	}
	return nil
}

// read reads the store into the board: the rest of the state, then each task; a new store has neither.
func (b *Board) read() error {
	db, err := b.store()
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if err := db.View(func(tx *bolt.Tx) error {
		rest := tx.Bucket(restBucket).Get(restKey)
		if rest == nil {
			return nil
		}
		b.rest = bytes.Clone(rest)
		if err := json.Unmarshal(rest, &b.st); err != nil {
			return fmt.Errorf("the board's state: %w", err)
		}
		b.st.Tasks = map[string]*Task{}
		return tx.Bucket(tasksBucket).ForEach(func(id, data []byte) error {
			t := &Task{}
			if err := json.Unmarshal(data, t); err != nil {
				return fmt.Errorf("task %s: %w", id, err)
			}
			b.st.Tasks[string(id)], b.saved[string(id)] = t, bytes.Clone(data)
			return nil
		})
	}); err != nil {
		return fmt.Errorf("read: %w", err)
	}
	return nil
}

// readLegacy reads into a new store the state.json beside it, the board's state from before the store, and returns
// its path for load to save and set aside; "" when there is none to import.
func (b *Board) readLegacy() (string, error) {
	legacy := filepath.Join(filepath.Dir(b.path), "state.json")
	if b.rest != nil || legacy == b.path {
		return "", nil
	}
	data, err := os.ReadFile(legacy) //nolint:gosec // the state's own folder
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("readLegacy: %w", err)
	}
	if err := json.Unmarshal(data, &b.st); err != nil {
		return "", fmt.Errorf("readLegacy: %s: %w", legacy, err)
	}
	return legacy, nil
}

// changes is what save writes: the rest of the state, and the tasks changed or gone since the last save.
func (b *Board) changes() (rest []byte, changed map[string][]byte, gone []string, err error) {
	st := b.st
	st.Tasks = nil
	if rest, err = json.Marshal(st); err != nil {
		return nil, nil, nil, fmt.Errorf("changes: %w", err)
	}
	changed = map[string][]byte{}
	for id, t := range b.st.Tasks {
		data, err := json.Marshal(t)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("changes: %w", err)
		}
		if !bytes.Equal(data, b.saved[id]) {
			changed[id] = data
		}
	}
	for id := range b.saved {
		if b.st.Tasks[id] == nil {
			gone = append(gone, id)
		}
	}
	return rest, changed, gone, nil
}

// save writes, in one transaction, the tasks that changed since the last save and the rest of the state if it
// changed, and drops the tasks gone from the board; callers hold mu.
func (b *Board) save() error {
	db, err := b.store()
	if err != nil {
		return fmt.Errorf("save: %w", err)
	}
	restData, changed, gone, err := b.changes()
	if err != nil {
		return fmt.Errorf("save: %w", err)
	}
	if len(changed) == 0 && len(gone) == 0 && bytes.Equal(restData, b.rest) {
		return nil
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		tasks := tx.Bucket(tasksBucket)
		for id, data := range changed {
			if err := tasks.Put([]byte(id), data); err != nil {
				return fmt.Errorf("task %s: %w", id, err)
			}
		}
		for _, id := range gone {
			if err := tasks.Delete([]byte(id)); err != nil {
				return fmt.Errorf("task %s: %w", id, err)
			}
		}
		if err := tx.Bucket(restBucket).Put(restKey, restData); err != nil {
			return fmt.Errorf("the board's state: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("save: %w", err)
	}
	if b.saved == nil {
		b.saved = map[string][]byte{}
	}
	b.rest = restData
	for id, data := range changed {
		b.writeClosed(taskOf(b.saved[id]), b.st.Tasks[id])
		b.saved[id] = data
	}
	for _, id := range gone {
		b.writeClosed(taskOf(b.saved[id]), nil)
		delete(b.saved, id)
	}
	return nil
}

// taskOf is the task a save wrote as data; nil for none.
func taskOf(data []byte) *Task {
	t := &Task{}
	if data == nil || json.Unmarshal(data, t) != nil {
		return nil
	}
	return t
}

func isClosed(t *Task) bool { return t != nil && (t.Status == "done" || t.Status == "dropped") }

// writeClosed keeps the copy of a closed task readable outside the board: t's at closedPath while t is done or
// dropped, the one was (t as last saved, nil for none) had removed when its path changed or t is open or gone (nil).
// It is only a copy, so a failure is logged, not returned.
func (b *Board) writeClosed(was, t *Task) {
	if b.closed == "" {
		return
	}
	path := ""
	if isClosed(t) {
		path = closedPath(b.closed, t)
	}
	if old := closedPath(b.closed, was); isClosed(was) && old != path {
		if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
			log.Printf("writeClosed: %v", err)
		}
	}
	if path == "" {
		return
	}
	var out bytes.Buffer
	err := b.copyTmpl.Execute(&out, t)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, out.Bytes(), 0o600)
	}
	if err != nil {
		log.Printf("writeClosed %s: %v", t.ID, err)
	}
}

// closedPath is pattern with t's values in its placeholders: {id}, {title}, {area}, {status}, {urgency}, {importance},
// {source} (brief when empty), {who}, and when t closed (else last changed): {date} (YYYY-MM-DD), {year}, {month},
// {day}, {week} (its Monday, as the logs name weeks). A value can't add or climb a folder: / and \ become -.
func closedPath(pattern string, t *Task) string {
	if t == nil {
		return ""
	}
	at := t.UpdatedAt
	if t.DoneAt != nil {
		at = *t.DoneAt
	}
	safe := func(v string) string {
		v = strings.NewReplacer("/", "-", "\\", "-", "\x00", "").Replace(strings.TrimSpace(v))
		if strings.Trim(v, ".") == "" && v != "" {
			return "-"
		}
		return v
	}
	title := []rune(cmp.Or(t.Title, t.ID))
	title = title[:min(len(title), 80)] // a file name's 255 bytes
	vars := map[string]string{"id": t.ID, "title": string(title), "area": t.Area, "status": t.Status, "urgency": t.Urgency,
		"importance": t.Importance, "source": cmp.Or(t.Source, "brief"), "who": t.Who, "date": at.Format(time.DateOnly),
		"year": at.Format("2006"), "month": at.Format("01"), "day": at.Format("02"), "week": weekOf(at)}
	pairs := make([]string, 0, 2*len(vars))
	for k, v := range vars {
		pairs = append(pairs, "{"+k+"}", safe(v))
	}
	return expand([]string{pattern}, pairs...)[0]
}

// closedFormat is what a closed task's copy says unless HIRDMAN_CLOSED_TEMPLATE names another: Markdown, its title,
// fields, story and history. A template gets the Task, its JSON names as Go's (.Title, .DoneAt, .History...), and join.
const closedFormat = `# {{or .Title .ID}}

- **id:** {{.ID}}
- **status:** {{.Status}}
{{with .DoneAt}}- **closed:** {{.Format "2006-01-02"}}
{{end}}{{with .Area}}- **area:** {{.}}
{{end}}{{with .Since}}- **since:** {{.}}
{{end}}{{with .Who}}- **who:** {{.}}
{{end}}{{with .Jira}}- **jira:** {{join . ", "}}
{{end}}{{with .Tags}}- **tags:** {{join . ", "}}
{{end}}{{range .Links}}- **link:** [{{or .label .url}}]({{.url}})
{{end}}{{with .Summary}}
{{.}}
{{end}}{{with .History}}
## History
{{range .}}
### {{.At.Format "2006-01-02 15:04"}} · {{.Actor}} · {{.Kind}}

{{.Text}}
{{end}}{{end}}`

// copyTemplate is the template file at path (~/ allowed) a closed task's copy is rendered with; closedFormat when "".
func copyTemplate(path, home string) (*template.Template, error) {
	text := closedFormat
	if path != "" {
		data, err := os.ReadFile(tilde(path, home)) //nolint:gosec // Eugene's own setting
		if err != nil {
			return nil, fmt.Errorf("copyTemplate: %w", err)
		}
		text = string(data)
	}
	//nolint:gosec // Eugene's own template, writing his own tasks to his own files
	t, err := template.New("closed").Funcs(template.FuncMap{"join": strings.Join}).Option("missingkey=zero").Parse(text)
	if err != nil {
		return nil, fmt.Errorf("copyTemplate: %w", err)
	}
	return t, nil
}

// checkClosed checks c's closedPath, an absolute path with closedPath's placeholders only, and closedTemplate.
func checkClosed(c *Config, home string) error {
	if p := tilde(closedPath(c.ClosedPath, &Task{}), home); c.ClosedPath != "" && (!filepath.IsAbs(p) || strings.ContainsAny(p, "{}")) {
		return fmt.Errorf("closedPath: %q, want an absolute path (~/ allowed) whose placeholders are closedPath's", c.ClosedPath)
	}
	if _, err := copyTemplate(c.ClosedTmpl, home); err != nil {
		return fmt.Errorf("closedTemplate: %w", err)
	}
	return nil
}

// tilde is path with a leading ~ as home.
func tilde(path, home string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[1:])
	}
	return path
}

// saveOrLog is save for the background loops, which have nobody to answer; callers hold mu.
func (b *Board) saveOrLog() {
	if err := b.save(); err != nil {
		log.Print(err)
	}
}

func (b *Board) note(t *Task, actor, kind, text string) { b.noteQ(t, actor, kind, text, 0) }

// noteQ adds a history entry with question number q, see Entry.Q.
func (b *Board) noteQ(t *Task, actor, kind, text string, q int) {
	e := Entry{At: time.Now(), Actor: actor, Kind: kind, Text: text, Q: q}
	t.History = append(t.History, e)
	t.UpdatedAt = time.Now()
	b.archive(&LogEntry{Entry: e, Task: t.ID, Title: t.Title, Area: t.Area})
}

// weekOf is the local Monday that starts t's week, as YYYY-MM-DD; it names the week's log file.
func weekOf(t time.Time) string {
	return t.AddDate(0, 0, -(int(t.Weekday())+6)%7).Format(time.DateOnly)
}

// archive appends e to its week's file; callers hold mu.
func (b *Board) archive(e *LogEntry) {
	f, err := os.OpenFile(filepath.Join(b.logDir, weekOf(e.At)+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("archive: %v", err)
		return
	}
	line, err := json.Marshal(e)
	if err == nil {
		_, err = f.Write(append(line, '\n'))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		log.Printf("archive: %v", err)
	}
}

// handleLog returns one week's entries: ?week=YYYY-MM-DD (any day of it), this week by default.
func (b *Board) handleLog(w http.ResponseWriter, r *http.Request) {
	week := weekOf(time.Now())
	if q := r.URL.Query().Get("week"); q != "" {
		d, err := time.Parse(time.DateOnly, q)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "week: want YYYY-MM-DD"})
			return
		}
		week = weekOf(d)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := []LogEntry{}
	// week is a formatted date, so the name stays inside logDir.
	if f, err := os.Open(filepath.Join(b.logDir, week+".jsonl")); err == nil { //nolint:gosec // see above
		rd := bufio.NewReader(f)
		for {
			line, err := rd.ReadBytes('\n')
			var e LogEntry
			if json.Unmarshal(line, &e) == nil {
				entries = append(entries, e)
			}
			if err != nil {
				break
			}
		}
		_ = f.Close() // read only: nothing to lose
	}
	older := false
	files, _ := os.ReadDir(b.logDir)
	for _, f := range files {
		older = older || strings.HasSuffix(f.Name(), ".jsonl") && f.Name() < week+".jsonl"
	}
	writeJSON(w, 200, map[string]any{"week": week, "entries": entries, "older": older})
}

func setStatus(t *Task, status string) {
	t.Status = status
	if status == "done" || status == "dropped" {
		if t.DoneAt == nil {
			now := time.Now()
			t.DoneAt = &now
		}
	} else {
		t.DoneAt = nil
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON: %v", err)
	}
}

func (b *Board) handleState(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tasks := make([]*Task, 0, len(b.st.Tasks))
	for _, t := range b.st.Tasks {
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].Order < tasks[j].Order || tasks[i].Order == tasks[j].Order && tasks[i].ID < tasks[j].ID
	})
	writeJSON(w, 200, map[string]any{"brief": b.st.Brief, "tasks": tasks, "log": b.st.Log, "briefs": b.st.Briefs, "seenAt": b.st.SeenAt,
		"config": map[string]any{"issue": os.Getenv("HIRDMAN_ISSUE_URL"), "pr": os.Getenv("HIRDMAN_PR_URL"), "areas": b.areas}})
}

// handleSeen marks the Digest tab seen now: it then shows only what moves after this.
func (b *Board) handleSeen(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.SeenAt = time.Now()
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"seenAt": b.st.SeenAt})
}

func (b *Board) handleBrief(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Brief = body
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, body)
}

// handleBriefRun briefs the areas the board's button names ({"areas": [ids]}, the ones the filter shows) now;
// an area with nothing to brief, or whose brief is running, is left out.
func (b *Board) handleBriefRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Areas []string `json:"areas"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Areas) == 0 {
		writeJSON(w, 400, map[string]string{"error": "areas: required, the ids of the areas to brief"})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for _, id := range body.Areas {
		i := slices.IndexFunc(b.areas, func(a Area) bool { return a.ID == id })
		if i < 0 {
			writeJSON(w, 400, map[string]string{"error": "areas: no area " + id + " in config.toml"})
			return
		}
		if b.briefs(&b.areas[i]) && !b.briefing(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		writeJSON(w, 409, map[string]string{"error": "nothing to brief: those areas have no brief, or theirs is running"})
		return
	}
	b.briefNow(ids...)
	writeJSON(w, 202, map[string]any{"status": "queued", "areas": ids})
}

// handlePull runs the roadmap run of the areas the board's "+ more" button names ({"areas": [ids]}, the ones the filter
// shows) now, for one new task each over their pull limit; an area with no roadmap files, or being briefed or pulled, is
// left out.
func (b *Board) handlePull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Areas []string `json:"areas"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Areas) == 0 {
		writeJSON(w, 400, map[string]string{"error": "areas: required, the ids of the areas to pull for"})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for _, id := range body.Areas {
		i := slices.IndexFunc(b.areas, func(a Area) bool { return a.ID == id })
		if i < 0 {
			writeJSON(w, 400, map[string]string{"error": "areas: no area " + id + " in config.toml"})
			return
		}
		if !b.briefing(id) && !b.pulling(id) && b.startPull(&b.areas[i], 1) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		writeJSON(w, 409, map[string]string{"error": "nothing to pull: those areas have no roadmap files, or are being briefed or pulled"})
		return
	}
	writeJSON(w, 202, map[string]any{"status": "started", "areas": ids})
}

// mergePatch returns t with patch's fields over it. jiraStatus and meeting merge per key, so updating one
// ticket keeps the others, and writing a meeting's brief keeps its time.
func mergePatch(t *Task, patch map[string]json.RawMessage) (Task, error) {
	var fields map[string]json.RawMessage
	if err := remarshal(t, &fields); err != nil {
		return Task{}, err
	}
	for _, k := range []string{"jiraStatus", "meeting"} {
		raw, ok := patch[k]
		if !ok {
			continue
		}
		var merged, m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return Task{}, fmt.Errorf("%s: %w", k, err)
		}
		if fields[k] != nil {
			if err := json.Unmarshal(fields[k], &merged); err != nil {
				return Task{}, fmt.Errorf("%s: %w", k, err)
			}
		}
		if merged == nil {
			merged = map[string]json.RawMessage{}
		}
		maps.Copy(merged, m)
		data, err := json.Marshal(merged)
		if err != nil {
			return Task{}, fmt.Errorf("%s: %w", k, err)
		}
		patch[k] = data
	}
	maps.Copy(fields, patch)
	var next Task
	if err := remarshal(fields, &next); err != nil {
		return Task{}, err
	}
	return next, nil
}

// remarshal moves from into to through JSON.
func remarshal(from, to any) error {
	data, err := json.Marshal(from)
	if err == nil {
		err = json.Unmarshal(data, to)
	}
	if err != nil {
		return fmt.Errorf("task: %w", err)
	}
	return nil
}

// defaultLevels sets an unset urgency or importance to medium: every task has both.
func defaultLevels(t *Task) {
	t.Urgency, t.Importance = cmp.Or(t.Urgency, "medium"), cmp.Or(t.Importance, "medium")
}

// goneGroups are the groups a field now says, each with what to set instead.
var goneGroups = map[string]string{"urgent": `urgency "high"`, "later": `urgency "low"`, "waiting_on_others": `status "waiting"`}

// badField says what is wrong with a merged task's area, group or levels, or "".
func (b *Board) badField(t *Task) string {
	levels := []string{"high", "medium", "low"}
	switch {
	case !slices.ContainsFunc(b.areas, func(a Area) bool { return a.ID == t.Area }):
		return "area: required, an id from config.toml's areas"
	case goneGroups[t.Group] != "":
		return fmt.Sprintf("group: %q is gone, set %s", t.Group, goneGroups[t.Group])
	case !slices.Contains(levels, t.Urgency) || !slices.Contains(levels, t.Importance):
		return "urgency, importance: want high, medium or low"
	case slices.ContainsFunc(t.Triggers, func(tr Trigger) bool {
		kinds := 0
		for _, set := range []bool{strings.TrimSpace(tr.On) != "", strings.TrimSpace(tr.JiraStatus) != "", tr.At != nil, strings.TrimSpace(tr.Event) != ""} {
			if set {
				kinds++
			}
		}
		return kinds != 1 || strings.TrimSpace(tr.Do) == ""
	}):
		return "triggers: each needs do and one of on (a branch), jiraStatus, at or event"
	case t.Meeting != nil && t.Meeting.Start.IsZero():
		return "meeting: needs start, an RFC 3339 time"
	}
	return ""
}

// whoSep splits a who that names several people: "Bar + Polina", "Bar/Polina", "Bar & Polina", "Bar and Polina".
var whoSep = regexp.MustCompile(`\s*(?:[,+&/]|\band\b)\s*`)

// fullNames rewrites t's who as full names, comma-separated, each once: a lone first name becomes the one full name
// with that first name on the board (this task included). The caller holds b.mu.
func (b *Board) fullNames(t *Task) {
	full := map[string][]string{} // lowercased first name: the full names that start with it
	for _, o := range append(slices.Collect(maps.Values(b.st.Tasks)), t) {
		for _, n := range whoSep.Split(strings.TrimSpace(o.Who), -1) {
			if first, _, ok := strings.Cut(n, " "); ok && !slices.Contains(full[strings.ToLower(first)], n) {
				full[strings.ToLower(first)] = append(full[strings.ToLower(first)], n)
			}
		}
	}
	var names []string
	for _, n := range whoSep.Split(strings.TrimSpace(t.Who), -1) {
		if f := full[strings.ToLower(n)]; len(f) == 1 {
			n = f[0]
		}
		if n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	t.Who = strings.Join(names, ", ")
}

// handleUpsert merges the body's fields into the task; history, job and files are server-owned.
func (b *Board) handleUpsert(w http.ResponseWriter, r *http.Request) { //nolint:funlen // one step per field rule, in order
	id := r.PathValue("id")
	var patch map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	delete(patch, "history")
	delete(patch, "job")
	delete(patch, "files")
	delete(patch, "id")
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.st.Tasks[id]
	if !ok {
		t = &Task{ID: id, Status: "todo", History: []Entry{}}
	}
	prevStatus := t.Status
	next, err := mergePatch(t, patch)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	defaultLevels(&next)
	b.fullNames(&next)
	linkPulls(&next, next.Summary)
	if bad := b.badField(&next); bad != "" {
		writeJSON(w, 400, map[string]string{"error": bad})
		return
	}
	if !ok && r.URL.Query().Get("actor") == "eugene" {
		b.note(&next, "eugene", "created", "Added on the board.")
	}
	if !ok {
		go b.prep(id)
	}
	if ok && next.Area != t.Area {
		b.note(&next, cmp.Or(r.URL.Query().Get("actor"), "agent"), "area", t.Area+" → "+next.Area)
	}
	// A session's findings often land in the story before its report; the brief's daily rewrites stay out of history.
	if ok && next.Summary != t.Summary && t.Job != nil && t.Job.Status == "running" {
		b.note(&next, cmp.Or(r.URL.Query().Get("actor"), "agent"), "summary", next.Summary)
	}
	if _, set := patch["status"]; set && next.Status != prevStatus {
		setStatus(&next, next.Status)
		if ok {
			// ?actor=eugene marks a drag on the board; the brief's writes leave it unset.
			b.note(&next, cmp.Or(r.URL.Query().Get("actor"), "agent"), "status", prevStatus+" → "+next.Status)
		}
		if next.Status == "done" {
			b.doneNow(&next)
		}
		if next.Status == "done" || next.Status == "dropped" {
			b.nudge() // its area may want a pull now, see duePulls
		}
		// Closed on the board; a session closing its own task stays open for Eugene.
		if (next.Status == "done" || next.Status == "dropped") && r.URL.Query().Get("actor") == "eugene" {
			b.stopSession(&next)
		}
	}
	next.UpdatedAt = time.Now()
	b.st.Tasks[id] = &next
	if err = b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, next)
}

func (b *Board) handleNote(w http.ResponseWriter, r *http.Request) {
	var e Entry
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil || e.Text == "" {
		writeJSON(w, 400, map[string]string{"error": "need {actor, kind, text}"})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.st.Tasks[r.PathValue("id")]
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such task"})
		return
	}
	q := 0
	if e.Kind == "question" { // a question that doesn't hold the session: it goes on, and Eugene answers it by its number
		for _, h := range t.History {
			if h.Kind == "question" {
				q = max(q, h.Q)
			}
		}
		q++
	}
	b.noteQ(t, e.Actor, e.Kind, e.Text, q)
	linkPulls(t, e.Text)
	// A session's report on its action ends the job; the session itself stays open. "claude" is the actor's name before the rename,
	// which skills and sessions started before it still post.
	if j := t.Job; j != nil && j.Status == "running" && j.Session != "" && (e.Actor == "agent" || e.Actor == "claude") && e.Kind == j.Action {
		now := time.Now()
		j.Status, j.EndedAt = "ok", &now
	}
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, t)
}

// handleEvent takes event {name}, something done outside the board (OliveTin's AWS login, a keyring unlock), and fires
// every trigger waiting for it; a busy task's fires on a later fireTriggers. It answers how many triggers it reached.
func (b *Board) handleEvent(w http.ResponseWriter, r *http.Request) {
	name, n, now := r.PathValue("name"), 0, time.Now()
	b.mu.Lock()
	for _, t := range b.st.Tasks {
		for i, tr := range t.Triggers {
			if tr.Event == name && tr.Fired == nil && tr.Arrived == nil && t.Status != "dropped" {
				t.Triggers[i].Arrived = &now
				n++
			}
		}
	}
	if n > 0 {
		b.saveOrLog()
	}
	b.mu.Unlock()
	b.fireTriggers(false)
	writeJSON(w, 200, map[string]int{"triggers": n})
}

// handleDelete removes the task and its attached files for good; the week's log keeps a line saying so.
func (b *Board) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.st.Tasks[id]
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such task"})
		return
	}
	b.stopSession(t)
	// A session the board can't stop (no pane) would write the task back on its next update.
	if b.busy(t) {
		writeJSON(w, 409, map[string]string{"error": "The agent is working on this task"})
		return
	}
	if filepath.IsLocal(id) {
		if err := os.RemoveAll(filepath.Join(filepath.Dir(b.path), "files", id)); err != nil { //nolint:gosec // filepath.IsLocal(id) above
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
	}
	b.note(t, "eugene", "delete", "Deleted from the board.")
	delete(b.st.Tasks, id)
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"deleted": id})
}

// handleCombine folds two tasks into one, {"with": id}: the older stays and takes the newer's history, story,
// references and files (see combine); the newer is removed, its session stopped as handleDelete does.
func (b *Board) handleCombine(w http.ResponseWriter, r *http.Request) {
	var req struct {
		With string `json:"with"`
	}
	id := r.PathValue("id")
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.With == "" || req.With == id {
		writeJSON(w, 400, map[string]string{"error": "need {with}: another task's id"})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	keep, ok1 := b.st.Tasks[id]
	gone, ok2 := b.st.Tasks[req.With]
	if !ok1 || !ok2 {
		writeJSON(w, 404, map[string]string{"error": "no such task"})
		return
	}
	if older(gone, keep) {
		keep, gone = gone, keep
	}
	b.stopSession(gone)
	// A session the board can't stop (no pane) would write the newer task back on its next update.
	if b.busy(gone) {
		writeJSON(w, 409, map[string]string{"error": fmt.Sprintf("The agent is working on “%s”", gone.Title)})
		return
	}
	if err := b.combine(keep, gone); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	delete(b.st.Tasks, gone.ID)
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, keep)
}

// older reports whether a started before c: by their since dates when both have one and they differ, else by
// their first history entries.
func older(a, c *Task) bool {
	if a.Since != "" && c.Since != "" && a.Since != c.Since {
		return a.Since < c.Since
	}
	first := func(t *Task) time.Time {
		if len(t.History) > 0 {
			return t.History[0].At
		}
		return t.UpdatedAt
	}
	return first(a).Before(first(c))
}

// combine moves gone's history, story, references and files into keep; keep's own fields win where both have
// one. A file whose move fails stays gone's, so nothing is lost. Callers hold mu.
func (b *Board) combine(keep, gone *Task) error {
	if err := b.moveFiles(keep, gone); err != nil {
		return err
	}
	keep.History = append(keep.History, gone.History...)
	slices.SortStableFunc(keep.History, func(x, y Entry) int { return x.At.Compare(y.At) })
	if gone.Summary != "" {
		keep.Summary = strings.TrimSpace(keep.Summary + "\n\n**" + gone.Title + "**: " + gone.Summary)
	}
	same := func(x, y string) bool { return x == y }
	keep.Tags = union(keep.Tags, gone.Tags, same)
	keep.Jira = union(keep.Jira, gone.Jira, same)
	keep.Links = union(keep.Links, gone.Links, maps.Equal)
	keep.Messages = union(keep.Messages, gone.Messages, maps.Equal)
	keep.Triggers = append(keep.Triggers, gone.Triggers...)
	for k, v := range gone.JiraStatus {
		if _, ok := keep.JiraStatus[k]; !ok {
			if keep.JiraStatus == nil {
				keep.JiraStatus = map[string]string{}
			}
			keep.JiraStatus[k] = v
		}
	}
	who := union(whoSep.Split(keep.Who, -1), whoSep.Split(gone.Who, -1), same)
	keep.Who = strings.Join(slices.DeleteFunc(who, func(n string) bool { return n == "" }), ", ")
	keep.WaitingFor = cmp.Or(keep.WaitingFor, gone.WaitingFor)
	keep.Since = cmp.Or(keep.Since, gone.Since)
	if keep.Thread == nil {
		keep.Thread = gone.Thread
	}
	b.note(keep, "eugene", "combine", fmt.Sprintf("Combined with “%s” (%s), which is removed.", gone.Title, gone.ID))
	return nil
}

// moveFiles moves gone's attached files to keep's folder, one at a time. Callers hold mu.
func (b *Board) moveFiles(keep, gone *Task) error {
	files := filepath.Join(filepath.Dir(b.path), "files")
	if len(gone.Files) > 0 && !filepath.IsLocal(keep.ID) {
		return fmt.Errorf("moveFiles: task id %q can't hold files", keep.ID)
	}
	for len(gone.Files) > 0 {
		f := gone.Files[0]
		to := filepath.Join(files, keep.ID, filepath.Base(f))
		if slices.Contains(keep.Files, to) {
			to = filepath.Join(files, keep.ID, gone.ID+"-"+filepath.Base(f))
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return fmt.Errorf("moveFiles: %w", err)
		}
		if err := os.Rename(f, to); err != nil {
			return fmt.Errorf("moveFiles: %w", err)
		}
		keep.Files, gone.Files = append(keep.Files, to), gone.Files[1:]
	}
	if filepath.IsLocal(gone.ID) {
		if err := os.RemoveAll(filepath.Join(files, gone.ID)); err != nil {
			return fmt.Errorf("moveFiles: %w", err)
		}
	}
	return nil
}

// union is a with each of c's items it lacks appended.
func union[T any](a, c []T, eq func(x, y T) bool) []T {
	for _, x := range c {
		if !slices.ContainsFunc(a, func(y T) bool { return eq(x, y) }) {
			a = append(a, x)
		}
	}
	return a
}

// ask puts question, an AskUserQuestion input, on task id while its session waits for Eugene to answer it on the board
// (handleAnswer), and returns his answers, none when he hands it back to the session's terminal; !ok when the task has
// no session, a question already waits on it, or done closes first (a timeout, a board restart).
func (b *Board) ask(done <-chan struct{}, id string, question json.RawMessage) (answers map[string]string, ok bool) {
	ch := make(chan map[string]string, 1)
	b.mu.Lock()
	t, found := b.st.Tasks[id]
	if !found || t.Job == nil || b.asks[id] != nil {
		b.mu.Unlock()
		return nil, false
	}
	if b.asks == nil {
		b.asks = map[string]chan map[string]string{}
	}
	b.asks[id], t.Job.Question = ch, question
	b.saveOrLog()
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.asks[id] != ch {
			return // answered, and handleAnswer cleared it
		}
		delete(b.asks, id)
		if t, ok := b.st.Tasks[id]; ok && t.Job != nil {
			t.Job.Question = nil
		}
		b.saveOrLog()
	}()
	select {
	case answers = <-ch:
		return answers, true
	case <-done:
		return nil, false
	}
}

// handleAsk is a session's AskUserQuestion hook (see spawnSession): the question shows on the task, and the request
// holds until Eugene answers there (see ask), its reply answering the tool. An empty reply hands the question to
// the session's own prompt in its terminal, as does the hook's request failing: a timeout, a board restart.
func (b *Board) handleAsk(w http.ResponseWriter, r *http.Request) {
	var hook struct {
		ToolInput json.RawMessage `json:"tool_input"`
	}
	var input map[string]any
	if err := json.NewDecoder(r.Body).Decode(&hook); err != nil || json.Unmarshal(hook.ToolInput, &input) != nil || input == nil {
		writeJSON(w, 400, map[string]string{"error": "need a PreToolUse hook's input"})
		return
	}
	answers, _ := b.ask(r.Context().Done(), r.PathValue("id"), hook.ToolInput)
	if len(answers) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	input["answers"] = answers
	writeJSON(w, 200, map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PreToolUse", "permissionDecision": "allow", "updatedInput": input}})
}

// answerText is answers to question, an AskUserQuestion input, a line each: "question → answer".
func answerText(question json.RawMessage, answers map[string]string) string {
	var asked struct {
		Questions []struct {
			Question string `json:"question"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(question, &asked) // ask's callers took only an object
	lines := make([]string, 0, len(asked.Questions))
	for _, q := range asked.Questions {
		lines = append(lines, q.Question+" → "+answers[q.Question])
	}
	return strings.Join(lines, "\n")
}

// openQuestion is t's question note number q while no answer note names it.
func openQuestion(t *Task, q int) (Entry, bool) {
	var asked Entry
	for _, e := range t.History {
		switch {
		case e.Q != q:
		case e.Kind == "question":
			asked = e
		case e.Kind == "answer":
			return Entry{}, false
		}
	}
	return asked, asked.Q != 0
}

// answerQuestion answers question note q with text: the answer goes into the history and to the task's session, typed
// into it while it runs, else it is continued or resumed on it, as a press of Act would. Callers hold mu.
func (b *Board) answerQuestion(t *Task, q int, text string) (int, error) {
	asked, ok := openQuestion(t, q)
	if !ok {
		return 409, fmt.Errorf("no open question Q%d on this task", q)
	}
	if strings.TrimSpace(text) == "" {
		return 400, errors.New("write the answer")
	}
	b.noteQ(t, "eugene", "answer", text, q)
	msg := fmt.Sprintf("Eugene answered Q%d (%s): %s", q, asked.Text, text)
	if !b.busy(t) {
		b.start(t, actRequest{Action: "act", Comment: msg})
	} else if b.sessionPane(t.Job) {
		if err := b.sendText(t.Job.Pane, msg); err != nil {
			b.note(t, "agent", "session", "Could not pass the answer to the session: "+err.Error())
		}
	} // a headless run: the task's next session reads the answer in its history
	return 200, nil
}

// handleAnswer answers the question a task's session waits on: {"answers": {question: answer}}, an answer being an
// option's label, several joined by ", " as the agent's own prompt does, or Eugene's own words. No answers hand the
// question back to the session's terminal. {"question": n, "text": answer} answers question note Qn instead.
func (b *Board) handleAnswer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Answers  map[string]string `json:"answers"`
		Question int               `json:"question"`
		Text     string            `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := r.PathValue("id")
	t, ok := b.st.Tasks[id]
	if ok && req.Question > 0 {
		if code, err := b.answerQuestion(t, req.Question, req.Text); err != nil {
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		if err := b.save(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, t)
		return
	}
	ch := b.asks[id]
	if !ok || ch == nil || t.Job == nil {
		writeJSON(w, 409, map[string]string{"error": "no question is waiting on this task"})
		return
	}
	text := "Answer it in the session's terminal."
	if len(req.Answers) > 0 {
		text = answerText(t.Job.Question, req.Answers)
	}
	ch <- req.Answers
	delete(b.asks, id)
	t.Job.Question = nil
	b.note(t, "eugene", "answer", text)
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, t)
}

const maxAttach = 32 << 20

// handleAttach stores the multipart "file" fields in files/<id>/ next to the state file and lists
// them on the task, so the next session on it reads them. A file with the same name is replaced.
func (b *Board) handleAttach(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAttach)
	if err := r.ParseMultipartForm(maxAttach); err != nil { //nolint:gosec // the body is capped by MaxBytesReader above
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	uploads := r.MultipartForm.File["file"]
	id := r.PathValue("id")
	// The id and the file names become paths: keep each a single plain name.
	if len(uploads) == 0 || !filepath.IsLocal(id) || slices.ContainsFunc(uploads, func(fh *multipart.FileHeader) bool {
		name := filepath.Base(fh.Filename)
		return name == "." || !filepath.IsLocal(name)
	}) {
		writeJSON(w, 400, map[string]string{"error": "need one or more files, each with a plain name"})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.st.Tasks[id]
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such task"})
		return
	}
	dir := filepath.Join(filepath.Dir(b.path), "files", id)
	var names []string
	for _, fh := range uploads {
		name := filepath.Base(fh.Filename)
		path := filepath.Join(dir, name)
		if err := saveUpload(fh, path); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if !slices.Contains(t.Files, path) {
			t.Files = append(t.Files, path)
		}
		names = append(names, name)
	}
	b.note(t, "eugene", "attach", strings.Join(names, ", "))
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, t)
}

// handleFile serves one of the task's attached files for the page to open. Text of any kind goes out as plain text,
// so the browser shows it instead of downloading or rendering it, and no script in a file may run on the board's origin.
func (b *Board) handleFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path := ""
	b.mu.Lock()
	if t, ok := b.st.Tasks[r.PathValue("id")]; ok {
		if i := slices.IndexFunc(t.Files, func(f string) bool { return filepath.Base(f) == name }); i >= 0 {
			path = t.Files[i]
		}
	}
	b.mu.Unlock()
	f, err := os.Open(path)
	if path == "" || err != nil {
		writeJSON(w, 404, map[string]string{"error": "no such file"})
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if strings.HasPrefix(mime.TypeByExtension(filepath.Ext(name)), "text/") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Content-Security-Policy", "script-src 'none'")
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

func saveUpload(fh *multipart.FileHeader, path string) error {
	src, err := fh.Open()
	if err != nil {
		return fmt.Errorf("saveUpload: %w", err)
	}
	defer func() { _ = src.Close() }()
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // path is checked by handleAttach
		return fmt.Errorf("saveUpload: %w", err)
	}
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // path is checked by handleAttach
	if err != nil {
		return fmt.Errorf("saveUpload: %w", err)
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("saveUpload: %w", err)
	}
	return nil
}

type actRequest struct {
	Action  string `json:"action"` // reply | act | qa | drop; update comes from the Jira watcher
	Comment string `json:"comment"`
	Key     string `json:"key"`   // qa only: the Jira key to move
	Fresh   bool   `json:"fresh"` // a new agent session, not the task's last one resumed or continued
}

func (b *Board) handleAct(w http.ResponseWriter, r *http.Request) {
	var req actRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.st.Tasks[r.PathValue("id")]
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such task"})
		return
	}
	switch req.Action {
	case "drop":
		setStatus(t, "dropped")
		b.nudge() // its area may want a pull now, see duePulls
		b.stopSession(t)
		b.note(t, "eugene", "drop", strings.TrimSpace("Dropped. "+req.Comment))
	case "reply", "act", "qa":
		if req.Action == "qa" && !slices.Contains(t.Jira, req.Key) {
			writeJSON(w, 400, map[string]string{"error": "qa needs one of this task's Jira keys"})
			return
		}
		if b.busy(t) {
			if code, err := b.addGuidance(t, req); err != nil {
				writeJSON(w, code, map[string]string{"error": err.Error()})
				return
			}
			break
		}
		text := req.Comment
		if req.Action == "qa" {
			text = strings.TrimSpace("Move " + req.Key + " to QA - Staging. " + req.Comment)
		}
		if text == "" {
			text = "(no guidance)"
		}
		b.note(t, "eugene", req.Action, text)
		b.start(t, req)
	default:
		writeJSON(w, 400, map[string]string{"error": "action must be reply, act, qa or drop"})
		return
	}
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, t)
}

// handleDiff is, for the page's Diff view, the diff of each open pull request task id links against its base
// branch: its worktree's in the task's folder, uncommitted changes too, else its branch's there (see branchDiff).
func (b *Board) handleDiff(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	t, ok := b.st.Tasks[r.PathValue("id")]
	var pages []string
	var dir string
	var err error
	if ok {
		pages = taskPulls(t)
		dir, err = b.dirFor(t)
	}
	b.mu.Unlock()
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such task"})
		return
	}
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	var diff strings.Builder
	open := 0
	for _, page := range pages {
		var p ghPull
		if err := ghGet(ghAPIURL(page), &p); err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		if p.State != "open" {
			continue
		}
		open++
		d, err := branchDiff(dir, p.Head.Ref, p.Base.Ref)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		diff.WriteString(d)
	}
	if open == 0 {
		writeJSON(w, 404, map[string]string{"error": "no open pull request linked"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := io.WriteString(w, diff.String()); err != nil {
		log.Printf("handleDiff: %v", err)
	}
}

// actRule is what act asks; a trigger's own instruction is done the same way.
const actRule = `Do the task itself, and what Eugene's guidance asks, as far as it can be done safely now. If that is getting
missing information, investigate (Jira, chat, code, public API) and answer it yourself; if only a person can answer it,
ask them in the thread where the item came from and send it. Follow the CLAUDE.md, skills and memory of the folder you
run in, which the task's area picks (in the be repo: branch from development, pre-PR checklist, PR review post).
Never merge, push to main, deploy or touch prod data. A task with source "roadmap" came from the roadmap file its
summary names: once the work is done, mark its item done there, the way that file marks done items, in the work's
own commit when git tracks the file, or just edited when it doesn't. Write every Jira key in full (TMDV-1925, never a
bare 1925) and put each key the task concerns in task.jira. Each message you send goes in task.messages as {label, room,
event, url}, the url being its link from read_room; a PUT of either list replaces it, so keep what is there.`

// actionRules says what each action means; a session is sent only its own.
var actionRules = map[string]string{
	"reply": `Write the reply to the person in the task and SEND it now, in the room and thread where they raised it
(task.thread names the room, reply_to and thread when known; otherwise find the message with kith-mcp).
Write in that room's language and in Eugene's voice. Send once: never retry inside the room's cooldown,
and report exactly what kith answered, "sent" or "drafted". A Jira question gets a Jira comment instead.
An email (task.thread.email is its Gmail thread id) gets a Gmail draft reply in that thread, never a sent one.`,
	"act": actRule,
	"qa": `The task is done but its Jira ticket is still before QA. Transition that one key to "QA - Staging"
(read its transitions first). A sub-task that has no QA state goes straight to Done. Change nothing else, then
record the new status: PUT {"jiraStatus": {"<KEY>": "<status now>"}}.`,
	"update": `The update came from the Jira feed, not from Eugene. Read the ticket in Jira (status, newest
comments) and refresh this task: summary (what changed, who said what), jiraStatus, messages. If the update asks
something of Eugene (a mention, a question, an assignment), set group "waiting_on_you" and status "todo".
Never send messages and never change Jira on an update.`,
	"trigger": `The trigger (one of task.triggers) fired: a pull request the task links reached its branch, one of the
task's Jira keys reached its status, or its time came. Do what the trigger says: it is Eugene's own instruction,
given ahead. ` + actRule,
}

// jiraRule is added to act's and a trigger's rules when HIRDMAN_JIRA_UPDATES is on and the task has Jira keys. Who
// takes over a ticket's other part (e.g. the frontend) is the folder's own knowledge, not the board's.
const jiraRule = `Jira updates are on: keep the task's Jira keys (task.jira) in step with the work, reading each key's
transitions first. When you start work on a key that is before In Progress, move it to In Progress. It moves on only once
the work is on staging, never when a pull request opens: if that happens while you are here, move it then, else leave a
trigger on the branch staging deploys from to do it. On staging a key goes to "QA - Staging" (a sub-task with no QA state
to Done), unless another part of it is still to be built elsewhere (the frontend): then hand it over the way the
folder's CLAUDE.md or memory says. Record each move: PUT {"jiraStatus": {"<KEY>": "<status now>"}}.`

// rule is what action asks of a session on t.
func (b *Board) rule(t *Task, action string) string {
	if b.jira && len(t.Jira) > 0 && (action == "act" || action == "trigger") {
		return actionRules[action] + "\n" + jiraRule
	}
	return actionRules[action]
}

func (b *Board) prompt(t *Task, req actRequest) (string, error) {
	view := *t
	view.Job = nil
	taskJSON, err := json.Marshal(view)
	if err != nil {
		return "", fmt.Errorf("prompt: %w", err)
	}
	guidance := req.Comment
	if guidance == "" {
		guidance = "none"
	}
	var sb strings.Builder
	// A press into the task's session sends only its message: the session has the task and the board's ways already.
	if t.Job != nil && t.Job.SessionID != "" && req.Action != "update" {
		if req.Action == "trigger" {
			fmt.Fprintf(&sb, "A trigger Eugene set on this task fired: %s\n", guidance)
		} else {
			fmt.Fprintf(&sb, "Eugene pressed %q on this task again. Eugene's guidance: %s\n", req.Action, guidance)
		}
		if req.Action == "qa" {
			fmt.Fprintf(&sb, "Jira key to move: %s\n", req.Key)
		}
		if len(t.Files) > 0 {
			fmt.Fprintf(&sb, "The task's attached files: %s\n", strings.Join(t.Files, ", "))
		}
		if !slices.Contains(t.Job.Rules, req.Action) {
			fmt.Fprintf(&sb, "\nWhat to do: %s\n\n", b.rule(t, req.Action))
		}
		fmt.Fprintf(&sb, "When it is done, post your report as before, with kind %q.\n", req.Action)
		return sb.String(), nil
	}
	switch req.Action {
	case "update":
		fmt.Fprintf(&sb, "A Jira update arrived for an item of Eugene's Hirdman board (%s). Nobody is watching this run.\n\nTask:\n%s\n\nThe update: %s\n", b.selfURL, taskJSON, guidance)
	case "trigger":
		fmt.Fprintf(&sb, "A trigger Eugene set on an item of his Hirdman board (%s) fired.\n\nTask:\n%s\n\nThe trigger: %s\n", b.selfURL, taskJSON, guidance)
	default:
		fmt.Fprintf(&sb, "Eugene pressed %q on an item of his Hirdman board (%s).\n\nTask:\n%s\n\nEugene's guidance: %s\n", req.Action, b.selfURL, taskJSON, guidance)
	}
	if req.Action == "qa" {
		fmt.Fprintf(&sb, "Jira key to move: %s\n", req.Key)
	}
	if len(t.Files) > 0 {
		sb.WriteString("Eugene attached files to this task (task.files): read them, they are part of it.\n")
	}
	fmt.Fprintf(&sb, "\nWhat to do: %s\n\nKeep the board current while you work (JSON body, fields merge):\n"+
		"  curl -s -X PUT %[2]s/api/tasks/%[3]s -H 'Content-Type: application/json' -d '{\"status\":\"waiting\",\"waitingFor\":\"PR review\"}'   # todo|doing|waiting|done|dropped; waitingFor: what who owes; start it with \"PR review\" when that is all, and the merge closes the task\n"+
		"  curl -s -X PUT %[2]s/api/tasks/%[3]s -H 'Content-Type: application/json' -d '{\"triggers\":[{\"on\":\"main\",\"do\":\"...\"}]}'   # work left for after the merge: a session starts on the task to do it once a pull request it links reaches that branch (or \"at\": an RFC 3339 time, or \"jiraStatus\", or \"event\": \"aws-login\" or \"keyring-unlocked\", for work halted until Eugene logs in to AWS or unlocks the keyring); this replaces task.triggers, so keep the ones it has; the merge doesn't close a task with one not fired yet\n"+
		"  curl -s -X PUT %[2]s/api/tasks/%[3]s -H 'Content-Type: application/json' -d '{\"summary\":\"...\"}'    # the story as it stands: what was asked, what is done, what is left; rewrite it whenever the work moves on, not only when the ask changes\n"+"  curl -s -X PUT %[2]s/api/tasks/%[3]s -H 'Content-Type: application/json' -d '{\"next\":\"...\"}'    # what Eugene has to do next, one short line (\"review PR #12\", \"answer the TMDV-1870 question\"); \"\" when nothing\n"+
		"Keep every field true as the work moves on: status, who, waitingFor (clear it once answered), jiraStatus. The title is a short name of the thing\n"+
		"(\"TMDV-1870 All Matches sort by time\"): who owes what, since when, answered or not go in those fields; shorten a title that carries them.\n",
		b.rule(t, req.Action), b.selfURL, t.ID)
	if req.Action == "update" {
		sb.WriteString("Your final message goes into the task's history as is: 2-4 plain lines saying what you did, what was sent or drafted, and links.\n")
	} else {
		fmt.Fprintf(&sb, "This is an interactive session Eugene may attach to and steer; the board does not see your final message. "+
			"When the action is done, post your report once, 2-4 plain lines saying what you did, what was sent or drafted, and links; "+
			"it goes into the task's history and marks the job finished:\n"+
			"  jq -n --arg text '...' '{actor: \"agent\", kind: \"%[3]s\", text: $text}' | curl -s -X POST %[1]s/api/tasks/%[2]s/notes -H 'Content-Type: application/json' -d @-\n"+
			"Then stay open for Eugene. To ask him something, use the hirdman MCP server's ask_board tool with task %[2]q: he answers on the task's card.\n"+questionRule, b.selfURL, t.ID, req.Action)
	}
	return sb.String(), nil
}

// questionRule is how a session asks Eugene without waiting, see answerQuestion.
const questionRule = "A question you can work around needn't wait: post it as a note of kind \"question\" (note_task with kind question), " +
	"carry on with what doesn't depend on it, and his answer comes into this session.\n"

// start runs the agent on t; callers hold mu. A Jira update runs headless; a button press gets an
// interactive session in the wezterm mux server, which outlives a board restart and can be attached to.
// The task keeps one agent conversation: a press goes into its open session, or resumes it once closed, unless req.Fresh.
func (b *Board) start(t *Task, req actRequest) {
	if req.Fresh {
		b.stopSession(t)
	}
	prev := t.Job
	t.Job = &Job{Action: req.Action, Status: "running", StartedAt: time.Now()}
	if prev != nil && !req.Fresh {
		t.Job.SessionID, t.Job.Rules = prev.SessionID, prev.Rules
	}
	prompt, err := b.prompt(t, req)
	if err == nil && req.Action == "update" {
		var dir string
		if dir, err = b.dirFor(t); err == nil {
			go b.run(b.agentFor("headless", t.Area, ""), t.ID, dir, req.Action, prompt, prev, b.mcpFor(t.Area, false))
			return
		}
	}
	verb := "Started"
	switch {
	case err != nil:
	case !req.Fresh && b.sessionPane(prev):
		verb, t.Job.Session, t.Job.Pane, t.Job.Remote = "Continued", prev.Session, prev.Pane, prev.Remote
		err = b.sendText(t.Job.Pane, prompt)
	default:
		resume := t.Job.SessionID != ""
		if resume {
			verb = "Resumed"
		} else {
			t.Job.SessionID = newSessionID()
		}
		t.Job.Session = t.ID + "-" + req.Action
		var dir string
		if dir, err = b.dirFor(t); err == nil {
			t.Job.Pane, err = b.spawnSession(b.agentFor("session", t.Area, ""), dir, t.ID, t.Job.Session,
				launch{mcp: b.mcpFor(t.Area, true), id: t.Job.SessionID, resume: resume, prompt: prompt})
		}
	}
	if err != nil {
		now := time.Now()
		t.Job.Status, t.Job.EndedAt = "failed", &now
		b.note(t, "agent", req.Action, "Could not start a session: "+err.Error())
		return
	}
	if !slices.Contains(t.Job.Rules, req.Action) {
		t.Job.Rules = append(slices.Clone(t.Job.Rules), req.Action)
	}
	where, attach := b.where(t.Job.Pane)
	if attach != "" {
		attach = " (" + attach + ")"
	}
	if ag := b.agentFor("session", t.Area, ""); remoteControl(b.iface(&ag)) {
		attach += ", or on claude.ai/code (remote control)"
	}
	b.note(t, "agent", "session", fmt.Sprintf("%s session %q in %s: attach there%s.", verb, t.Job.Session, where, attach))
}

// remoteControl reports whether interface i's sessions report a remote-control session.
func remoteControl(i *Interface, err error) bool { return err == nil && i.Session.RemoteEnv != "" }

// newSessionID is a random (v4) UUID, the form the agent's --session-id takes.
func newSessionID() string {
	var u [16]byte
	_, _ = rand.Read(u[:]) // crypto/rand never fails
	u[6], u[8] = u[6]&0x0f|0x40, u[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:])
}

// launch is what a session starts with: its MCP servers, its session id, to start or to resume, and its prompt.
type launch struct {
	mcp    mcpSet
	id     string
	resume bool
	prompt string
}

// spawnSession opens an interactive session of agent ag named name on task id, as l says, and returns its id in its host,
// a wezterm pane id by default ("" in a terminal command line, which the board can't watch).
// The session closes when the agent exits, so a live session in the host means a live agent.
func (b *Board) spawnSession(ag Agent, dir, id, name string, l launch) (string, error) {
	i, err := b.iface(&ag)
	if err != nil {
		return "", fmt.Errorf("spawn: %w", err)
	}
	// Its questions wait on the board (handleAsk) for up to a day; the task id is path-escaped, so it can't break the quotes.
	post := func(path string) string {
		return fmt.Sprintf("curl -s -X POST '%s/api/tasks/%s/%s' -H 'Content-Type: application/json' --data-binary @-", b.selfURL, url.PathEscape(id), path)
	}
	report := post("session")
	if i.Session.RemoteEnv != "" { // its remote-control id, in the env its hooks get once it is connected
		report += ` -H "Hirdman-Remote: $` + i.Session.RemoteEnv + `"`
	}
	ask, _ := json.Marshal(post("ask")) //nolint:errchkjson // a string
	rep, _ := json.Marshal(report)      //nolint:errchkjson // a string
	var hooks bytes.Buffer
	if i.Session.Hooks != "" {
		filled := strings.NewReplacer("{ask}", string(ask), "{report}", string(rep)).Replace(i.Session.Hooks)
		if cerr := json.Compact(&hooks, []byte(filled)); cerr != nil {
			return "", fmt.Errorf("spawn: %s: its session hooks: %w", cmp.Or(ag.Interface, "claude-code"), cerr)
		}
	}
	start := map[string][]string{"{session}": i.Session.Start}
	if l.resume {
		start["{session}"] = i.Session.Resume
	}
	file, err := b.mcpFile(i, l.mcp.config)
	if err != nil {
		return "", fmt.Errorf("spawn: %w", err)
	}
	// zsh -lic gives the session the user's login env; the service's own PATH is bare.
	// The agent command and the prompt reach zsh as "$0" and "$@", never as shell text.
	session := slices.Concat([]string{"zsh", "-lic", `exec "$0" "$@"`},
		i.cliArgv(i.Session.Argv, &ag, l.mcp, start, "{prompt}", l.prompt, "{name}", name, "{id}", l.id, "{hooks}", hooks.String(), "{mcpFile}", file))
	if _, h, ok := b.host(); ok {
		return h.spawn(dir, name, session)
	}
	if len(b.terminal) > 0 {
		// shortcut: no pane to watch, so a session that dies without reporting keeps its task busy,
		// and a terminal that stays our child dies with a board restart; track its process if another terminal gets real use.
		cmd := exec.CommandContext(context.Background(), b.terminal[0], slices.Concat(b.terminal[1:], session)...) //nolint:gosec // HIRDMAN_TERMINAL is the service's own setting
		cmd.Dir = dir
		if err = cmd.Start(); err != nil {
			return "", fmt.Errorf("spawn: %w", err)
		}
		go func() { _ = cmd.Wait() }() // reap it; its exit says nothing about the session
		return "", nil
	}
	spawn := []string{"cli", "spawn", "--cwd", dir}
	if b.window {
		spawn = append(spawn, "--new-window")
	}
	pane, err := wezterm(slices.Concat(spawn, []string{"--"}, session))
	if err != nil && !b.window {
		// No GUI attached to take the tab (wezterm cli picks the last-focused client's window): open a mux window.
		pane, err = wezterm(slices.Concat(spawn, []string{"--new-window", "--"}, session))
	}
	return pane, err
}

// wezterm runs wezterm with args and returns its trimmed output.
func wezterm(args []string) (string, error) {
	return runCmd(append([]string{"wezterm"}, args...))
}

// runCmd runs argv and returns its trimmed output.
func runCmd(argv []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output() //nolint:gosec // the board's own host commands, args passed as argv
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("spawn: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("spawn: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// panes lists the wezterm mux's panes: id -> title.
func panes() (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "wezterm", "cli", "list", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("panes: %w", err)
	}
	var list []struct {
		PaneID int    `json:"pane_id"`
		Title  string `json:"title"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("panes: %w", err)
	}
	all := make(map[string]string, len(list))
	for _, p := range list {
		all[fmt.Sprint(p.PaneID)] = p.Title
	}
	return all, nil
}

// live asks the session host once, and returns whether a session runs as pane: the one named session, or any for "".
// Wezterm titles a pane with its session's name, and its pane ids start over with the mux, so a bare id could be someone
// else's pane by now; another host's session id is its own. A host that can't say for one pane counts it as live.
func (b *Board) live() (func(pane, session string) bool, error) {
	if _, h, ok := b.host(); ok {
		return func(pane, _ string) bool {
			_, err := runCmd(expand(h.Alive, "{id}", pane))
			_, exited := errors.AsType[*exec.ExitError](err)
			return !exited
		}, nil
	}
	all, err := panes()
	if err != nil {
		return nil, err
	}
	return func(pane, session string) bool {
		title, ok := all[pane]
		return ok && strings.Contains(title, session)
	}, nil
}

// paneAlive reports whether the host still has pane; if the host can't be asked, it assumes yes.
func (b *Board) paneAlive(pane string) bool {
	live, err := b.live()
	return err != nil || live(pane, "")
}

// sessionPane reports whether j's session is alive in its pane.
func (b *Board) sessionPane(j *Job) bool {
	if j == nil || j.Pane == "" {
		return false
	}
	live, err := b.live()
	return err == nil && live(j.Pane, j.Session)
}

// kill ends the session in pane.
func (b *Board) kill(pane string) error {
	if _, h, ok := b.host(); ok {
		_, err := runCmd(expand(h.Kill, "{id}", pane))
		return err
	}
	_, err := wezterm([]string{"cli", "kill-pane", "--pane-id", pane})
	return err
}

// where says where the session in pane runs, and how to attach to it ("" for no way the board knows).
func (b *Board) where(pane string) (where, attach string) {
	if name, h, ok := b.host(); ok {
		return name + " session " + pane, strings.NewReplacer("{id}", pane).Replace(h.Attach)
	}
	if pane != "" {
		return "wezterm pane " + pane, ""
	}
	return "your terminal", ""
}

// stopSession kills t's session pane, ending the agent in it, once Eugene closes, drops or deletes the task. Callers hold mu.
func (b *Board) stopSession(t *Task) {
	j := t.Job
	if !b.sessionPane(j) {
		return
	}
	if err := b.kill(j.Pane); err != nil {
		b.note(t, "agent", "session", fmt.Sprintf("Could not stop session %q: %v", j.Session, err))
		return
	}
	if j.Status == "running" {
		now := time.Now()
		j.Status, j.EndedAt = "stopped", &now
	}
	b.note(t, "agent", "session", fmt.Sprintf("Stopped session %q.", j.Session))
}

// addGuidance types Eugene's guidance into t's session while the agent works on it: Act then adds to the round,
// not starts one; other actions wait. It returns the HTTP status for its error. Callers hold mu.
func (b *Board) addGuidance(t *Task, req actRequest) (int, error) {
	text := req.Comment
	if req.Action != "act" || !b.sessionPane(t.Job) {
		return 409, errors.New("busy: the agent is already working on this task")
	}
	if strings.TrimSpace(text) == "" {
		return 400, errors.New("write the guidance to add to the agent's session")
	}
	if err := b.sendText(t.Job.Pane, text); err != nil {
		return 500, err
	}
	b.note(t, "eugene", "message", text)
	return 200, nil
}

// sendText types text into pane and submits it.
func (b *Board) sendText(pane, text string) error {
	if _, h, ok := b.host(); ok {
		for _, c := range h.Send {
			if _, err := runCmd(expand(c, "{id}", pane, "{text}", text)); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := wezterm([]string{"cli", "send-text", "--pane-id", pane, "--", text})
	if err == nil {
		_, err = wezterm([]string{"cli", "send-text", "--pane-id", pane, "--no-paste", "\r"})
	}
	return err
}

// maxRetries caps how often the board resumes or continues one job's session on its own.
const maxRetries = 3

// retryDelay is the wait before continuing a session after its first passing API error; it doubles with each retry.
var retryDelay = time.Minute

// passing are the StopFailure errors a retry can fix; the others (authentication_failed, billing_error,
// invalid_request, ...) need Eugene.
var passing = map[string]bool{"rate_limit": true, "overloaded": true, "server_error": true, "unknown": true}

const resumePrompt = "The Hirdman board resumed this session: its terminal closed before you reported back (a restart or a crash). " +
	"Check what was already done (messages sent, commits, pushes, board updates) and carry on from there without repeating any of it; " +
	"then report as asked."

// busy reports whether t has a job still running; a session whose pane is gone ended without reporting,
// and is resumed, or else marked failed so the buttons work again. Callers hold mu.
func (b *Board) busy(t *Task) bool {
	if t.Job == nil || t.Job.Status != "running" {
		return false
	}
	if t.Job.Pane == "" || b.paneAlive(t.Job.Pane) || b.resume(t) {
		return true
	}
	now := time.Now()
	t.Job.Status, t.Job.EndedAt = "failed", &now
	b.note(t, "agent", t.Job.Action, fmt.Sprintf("Session %q ended without reporting back.", t.Job.Session))
	return false
}

// resume reopens t's session in a new pane, up to maxRetries times a job; a session started before the board knew
// session ids can't be. Callers hold mu.
func (b *Board) resume(t *Task) bool {
	j := t.Job
	if j.SessionID == "" || j.Retries >= maxRetries {
		return false
	}
	dir, err := b.dirFor(t)
	pane := ""
	if err == nil {
		pane, err = b.spawnSession(b.agentFor("session", t.Area, ""), dir, t.ID, j.Session,
			launch{mcp: b.mcpFor(t.Area, true), id: j.SessionID, resume: true, prompt: resumePrompt})
	}
	if err != nil {
		b.note(t, "agent", "session", fmt.Sprintf("Could not resume session %q: %v", j.Session, err))
		return false
	}
	j.Pane = pane
	j.Retries++
	where, _ := b.where(pane)
	b.note(t, "agent", "session", fmt.Sprintf("Session %q closed before reporting back; resumed it in %s.", j.Session, where))
	return true
}

// handleSessionHook takes a session's Stop, StopFailure and SessionEnd hooks (see spawnSession). A turn that ends before
// the report goes into the history as the agent's message, as the board sees nothing else of its terminal. A turn stopped
// by a passing API error is continued after a backoff, up to maxRetries times a job; any other is noted for Eugene.
// Eugene exiting the session ends its job, so it isn't resumed. Each hook also brings the session's remote-control id,
// which the page links to.
func (b *Board) handleSessionHook(w http.ResponseWriter, r *http.Request) {
	var hook struct {
		Event  string `json:"hook_event_name"`
		Reason string `json:"reason"`
		Error  string `json:"error"`
		Last   string `json:"last_assistant_message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&hook); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := r.PathValue("id")
	t, ok := b.st.Tasks[id]
	if !ok || t.Job == nil || t.Job.Status != "running" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	j := t.Job
	remote := r.Header.Get("Hirdman-Remote")
	learned := remoteRe.MatchString(remote) && remote != j.Remote
	if learned {
		j.Remote = remote
	}
	switch {
	case hook.Event == "Stop" && hook.Last != "":
		b.note(t, "agent", "message", hook.Last)
	case hook.Event == "SessionEnd" && (hook.Reason == "prompt_input_exit" || hook.Reason == "logout"):
		now := time.Now()
		j.Status, j.EndedAt = "stopped", &now
		b.note(t, "agent", "session", fmt.Sprintf("Session %q was exited before reporting back.", j.Session))
	case hook.Event == "StopFailure" && passing[hook.Error] && j.Retries < maxRetries:
		// shortcut: a usage limit that resets hours away uses up the retries in minutes; read its reset time if that bites.
		// shortcut: a board restart drops a pending continue; save it on the job if that bites.
		wait := retryDelay << j.Retries
		j.Retries++
		b.note(t, "agent", "session", fmt.Sprintf("Session %q stopped: %s. Continuing it in %s.", j.Session, cmp.Or(hook.Last, hook.Error), wait))
		time.AfterFunc(wait, func() { b.continueSession(id, j) })
	case hook.Event == "StopFailure":
		b.note(t, "agent", "session", fmt.Sprintf("Session %q stopped: %s. It waits for you in its terminal.", j.Session, cmp.Or(hook.Last, hook.Error)))
	case !learned:
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := b.save(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// remoteRe is a claude.ai/code session id, which goes into the page's link.
var remoteRe = regexp.MustCompile(`^session_[A-Za-z0-9]+$`)

// mcpInstructions reach every Claude Code session that has the board's MCP server, a resumed one too, which keeps none of
// the hooks spawnSession gave it.
const mcpInstructions = "Hirdman is Eugene's task board. A conversation it started on a task opens with the board's prompt, " +
	"which names the task and its id and asks for one report. Once that report is posted the board sees nothing more of the " +
	"conversation, whether it goes on in the board's pane or was resumed elsewhere (claude --resume, claude.ai). So from then on, " +
	"end every turn that did more work on the task with note_task: 1-3 plain lines on what changed; and call update_task when " +
	"its status, waitingFor, story, Eugene's next step, title or labels changed. To ask Eugene something on the task, use ask_board: he answers on the board. " +
	"A question you can work around goes in note_task with kind question instead: carry on, and his answer comes into the conversation. " +
	"In a conversation the board did not start on a task, leave these tools alone."

var mcpTools = func() []map[string]any {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	tool := func(name, desc string, props map[string]any) map[string]any {
		return map[string]any{"name": name, "description": desc, "inputSchema": map[string]any{
			"type": "object", "properties": props, "required": slices.Sorted(maps.Keys(props))}}
	}
	return []map[string]any{
		{"name": "note_task", "description": "Add an entry to a Hirdman task's history. Kind question asks Eugene without waiting: " +
			"the board numbers it (Q1, Q2, ...) and returns the number; carry on with what doesn't depend on it, and his answer comes into this session.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"task", "text"}, "properties": map[string]any{
				"task": str("the task's id"), "text": str("1-3 plain lines on what changed, or the question"),
				"kind": map[string]any{"type": "string", "enum": []string{"message", "question"}, "description": "message, the default, or question"}}}},
		tool("update_task", "Merge fields into a Hirdman task: status (todo|doing|waiting|done|dropped), waitingFor, summary, next (what Eugene has to do next, one line), "+
			"title (a short name of the thing), who, urgency and importance (high|medium|low), tags (the card's labels), jira (its keys), "+
			"links ([{label, url}]), triggers, meeting ({start, end, url, brief, notes}, merged per field); a list replaces the task's. As the board's PUT /api/tasks/{id} does.",
			map[string]any{"task": str("the task's id"), "fields": map[string]any{"type": "object"}}),
		{"name": "ask_board", "description": "Ask Eugene on a Hirdman task's card, as AskUserQuestion asks in the terminal, while " +
			"the board's session on it runs: the call waits until he answers there, hours maybe, and returns his answers, or says to ask in the terminal.",
			"inputSchema": map[string]any{"type": "object", "required": []string{"task", "questions"}, "properties": map[string]any{
				"task": str("the task's id"),
				"questions": map[string]any{"type": "array", "minItems": 1, "maxItems": 4, "items": map[string]any{
					"type": "object", "required": []string{"question", "header", "options"}, "properties": map[string]any{
						"question":    str("the whole question"),
						"header":      str("a label of at most 12 characters"),
						"multiSelect": map[string]any{"type": "boolean"},
						"options": map[string]any{"type": "array", "minItems": 2, "maxItems": 4, "items": map[string]any{
							"type": "object", "required": []string{"label"},
							"properties": map[string]any{"label": str("1-5 words"), "description": str("what picking it means")}}},
					}}}}}},
	}
}()

// progressEvery is how often ask_board tells a client that asked for progress that it still waits, so the client
// doesn't drop a call silent for too long (Claude Code's is 5 minutes).
var progressEvery = 30 * time.Second

// callAsk answers an ask_board call (id) on task: Eugene's answers, a line each, or where to ask instead. A call with a
// progress token gets an event stream: a progress notification every progressEvery while it waits, then the result.
func (b *Board) callAsk(w http.ResponseWriter, r *http.Request, id json.RawMessage, task string, questions json.RawMessage, token any) {
	type asked struct {
		Question string            `json:"question"`
		Options  []json.RawMessage `json:"options"`
	}
	var qs []asked
	result := make(chan string, 1)
	question, err := json.Marshal(map[string]json.RawMessage{"questions": questions})
	if err != nil || json.Unmarshal(questions, &qs) != nil || len(qs) == 0 ||
		slices.ContainsFunc(qs, func(q asked) bool { return q.Question == "" || len(q.Options) == 0 }) {
		result <- "Give ask_board one or more questions, each with its options."
	} else {
		go func() {
			answers, ok := b.ask(r.Context().Done(), task, question)
			switch {
			case !ok:
				result <- "The board can't take this question now (no session of its own on " + task + ", or another question waits): ask in your terminal."
			case len(answers) == 0:
				result <- "Eugene handed this question back: ask it in your terminal."
			default:
				result <- answerText(question, answers)
			}
		}()
	}
	reply := func(text string) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": text}}}}
	}
	if token == nil {
		writeJSON(w, 200, reply(<-result))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(v any) {
		data, _ := json.Marshal(v) //nolint:errchkjson // plain maps
		if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data); err == nil {
			_ = http.NewResponseController(w).Flush()
		}
	}
	tick := time.NewTicker(progressEvery)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case text := <-result:
			send(reply(text))
			return
		case <-tick.C:
			send(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{
				"progressToken": token, "progress": n, "message": "waiting for Eugene to answer on the board"}})
		}
	}
}

// handleMCP serves the board as an MCP server (streamable HTTP), so a session the board started can still report to its
// task once it has left the board's hooks behind, and any agent can ask Eugene on the board. Sessions get it with their
// MCP servers (see mcpFlags); for the others, register it at user scope:
// claude mcp add -s user -t http hirdman <HIRDMAN_URL>/mcp
func (b *Board) handleMCP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
			Name            string `json:"name"`
			Arguments       struct {
				Task      string          `json:"task"`
				Text      string          `json:"text"`
				Kind      string          `json:"kind"`
				Fields    json.RawMessage `json:"fields"`
				Questions json.RawMessage `json:"questions"`
			} `json:"arguments"`
			Meta struct {
				ProgressToken any `json:"progressToken"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": err.Error()}})
		return
	}
	if req.ID == nil { // a notification, e.g. notifications/initialized
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	switch p := req.Params; req.Method {
	case "initialize":
		reply["result"] = map[string]any{"protocolVersion": p.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "hirdman", "version": "1"}, "instructions": mcpInstructions}
	case "ping":
		reply["result"] = map[string]any{}
	case "tools/list":
		reply["result"] = map[string]any{"tools": mcpTools}
	case "tools/call":
		if p.Name == "ask_board" {
			b.callAsk(w, r, req.ID, p.Arguments.Task, p.Arguments.Questions, p.Meta.ProgressToken)
			return
		}
		text, failed := b.callTool(r.Context(), p.Name, p.Arguments.Task, p.Arguments.Text, p.Arguments.Kind, p.Arguments.Fields)
		reply["result"] = map[string]any{"isError": failed, "content": []any{map[string]any{"type": "text", "text": text}}}
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "no method " + req.Method}
	}
	writeJSON(w, 200, reply)
}

// callTool runs an MCP tool through the API's own handlers, so it keeps their rules (history entries, the job's end,
// field checks); it returns "ok" or what went wrong.
func (b *Board) callTool(ctx context.Context, name, task, text, kind string, fields json.RawMessage) (string, bool) {
	if name != "note_task" && name != "update_task" {
		return "no tool " + name, true
	}
	b.mu.Lock()
	_, ok := b.st.Tasks[task]
	b.mu.Unlock()
	if !ok { // upsert would create it
		return "no such task " + task, true
	}
	rec := httptest.NewRecorder()
	if name == "note_task" {
		if kind != "question" {
			kind = "message"
		}
		body, _ := json.Marshal(map[string]string{"actor": "agent", "kind": kind, "text": text}) //nolint:errchkjson // strings only
		b.handleNote(rec, toolRequest(ctx, task, body))
		var t Task
		if kind == "question" && rec.Code < 400 && json.Unmarshal(rec.Body.Bytes(), &t) == nil && len(t.History) > 0 {
			return fmt.Sprintf("ok, asked as Q%d", t.History[len(t.History)-1].Q), false
		}
	} else {
		b.handleUpsert(rec, toolRequest(ctx, task, fields))
	}
	if rec.Code >= 400 {
		return strings.TrimSpace(rec.Body.String()), true
	}
	return "ok", false
}

// toolRequest is the API request a tool call on task makes.
func toolRequest(ctx context.Context, task string, body []byte) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body))
	req.SetPathValue("id", task)
	return req
}

// continueSession types "continue" into j's session, if j is still id's running job and its session is live.
func (b *Board) continueSession(id string, j *Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t, ok := b.st.Tasks[id]; !ok || t.Job != j || j.Status != "running" || !b.sessionPane(j) {
		return
	}
	text := fmt.Sprintf("Continued session %q.", j.Session)
	if err := b.sendText(j.Pane, "continue"); err != nil {
		text = fmt.Sprintf("Could not continue session %q: %v", j.Session, err)
	}
	b.note(b.st.Tasks[id], "agent", "session", text)
	b.saveOrLog()
}

// reapSessions resumes or fails every session job whose pane is gone, so the board corrects itself without waiting
// for a button press on that task, and forgets the pane of an ended job whose session has closed since.
func (b *Board) reapSessions() {
	live, err := b.live()
	b.mu.Lock()
	defer b.mu.Unlock()
	reaped := false
	for _, t := range b.st.Tasks {
		j := t.Job
		if j != nil && j.Status == "running" && j.Pane != "" {
			pane := j.Pane
			reaped = !b.busy(t) || j.Pane != pane || reaped
		}
		// A session stays open after its report; once its pane is gone the task has no session to send to.
		if err == nil && j != nil && j.Status != "running" && j.Pane != "" && !live(j.Pane, j.Session) {
			j.Pane = ""
			reaped = true
		}
	}
	if reaped {
		b.saveOrLog()
	}
}

func (b *Board) logf(kind, format string, args ...any) {
	e := Entry{At: time.Now(), Actor: "agent", Kind: kind, Text: fmt.Sprintf(format, args...)}
	b.st.Log = append(b.st.Log, e)
	b.archive(&LogEntry{Entry: e})
	if len(b.st.Log) > logCap {
		b.st.Log = b.st.Log[len(b.st.Log)-logCap:]
	}
}

// run is a Jira update's headless run of agent ag in the task's folder, with MCP servers mcp; prev is the task's job
// before it, whose session the task keeps for its next Act.
func (b *Board) run(ag Agent, id, dir, action, prompt string, prev *Job, mcp mcpSet) {
	status, text := b.runAgent(ag, dir, prompt, mcp, false)

	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.st.Tasks[id]
	if !ok {
		return
	}
	now := time.Now()
	t.Job = &Job{Action: action, Status: status, StartedAt: t.Job.StartedAt, EndedAt: &now}
	if prev != nil {
		t.Job.Session, t.Job.Pane, t.Job.SessionID, t.Job.Rules, t.Job.Remote = prev.Session, prev.Pane, prev.SessionID, prev.Rules, prev.Remote
	}
	b.note(t, "agent", action, text)
	if err := b.save(); err != nil {
		log.Printf("save after %s on %s: %v", action, id, err)
	}
}

type streamEvent struct {
	Type    string `json:"type"`
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
}

// runAgent runs one headless session of agent ag with MCP servers mcp, without tools for noTools (a decision), and
// returns its final message. Claude Code's stream-json is read because `--output-format json` only prints at exit, and
// the process can linger after its result (async hooks); it's killed 30s after the result.
func (b *Board) runAgent(ag Agent, dir, prompt string, mcp mcpSet, noTools bool) (status, text string) {
	i, err := b.iface(&ag)
	if err != nil {
		return "failed", err.Error()
	}
	if !i.does("headless") {
		return "failed", fmt.Sprintf("runAgent: interface %s has no headless run", cmp.Or(ag.Interface, "claude-code"))
	}
	var on map[string][]string
	if noTools {
		on = map[string][]string{"{noTools}": i.NoTools}
	}
	file, err := b.mcpFile(i, mcp.config)
	if err != nil {
		return "failed", err.Error()
	}
	argv := i.cliArgv(i.Run.Argv, &ag, mcp, on, "{prompt}", prompt, "{mcpFile}", file)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the agent is config.toml's, the service's own setting
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HIRDMAN=1")
	// Own process group, so a timeout also kills its hooks and MCP servers.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return "failed", err.Error()
	}

	return readOutput(i.Run.Output, cmd, out, &stderr, cancel)
}

// readOutput is the status and final message of headless run cmd, from its stdout out as format says: "text", all it
// prints, or "stream-json", its result event, after which cancel ends it in 30s.
func readOutput(format string, cmd *exec.Cmd, out io.Reader, stderr *strings.Builder, cancel func()) (status, text string) {
	if format == "text" {
		all, rerr := io.ReadAll(io.LimitReader(out, 16<<20))
		if werr := cmd.Wait(); werr != nil || rerr != nil {
			return "failed", strings.TrimSpace(fmt.Sprintf("%v\n%s\n%s", cmp.Or(werr, rerr), all, stderr.String()))
		}
		return "ok", strings.TrimSpace(string(all))
	}
	var res *streamEvent
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		var ev streamEvent
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Type == "result" {
			res = &ev
			time.AfterFunc(30*time.Second, cancel)
			break
		}
	}
	werr := cmd.Wait()

	if res != nil {
		if res.IsError {
			return "failed", res.Result
		}
		return "ok", res.Result
	}
	msg := "no result from the agent"
	if werr != nil {
		msg += ": " + werr.Error()
	}
	if e := strings.TrimSpace(stderr.String()); e != "" {
		msg += "\n" + e
	}
	return "failed", msg
}

// failInterrupted marks the headless jobs a restart killed as failed; don't leave them looking alive.
// Sessions live on in their terminal.
func (b *Board) failInterrupted() {
	for _, t := range b.st.Tasks {
		if t.Job != nil && t.Job.Status == "running" && t.Job.Session == "" {
			t.Job.Status = "failed"
			b.note(t, "agent", t.Job.Action, "Interrupted: the board restarted while this was running.")
		}
	}
	for _, j := range b.st.Briefs {
		if j.Status == "running" {
			j.Status = "failed"
		}
	}
}

func (b *Board) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, err := w.Write(indexHTML); err != nil {
			log.Printf("index: %v", err)
		}
	})
	mux.HandleFunc("GET /api/state", b.handleState)
	mux.HandleFunc("GET /api/log", b.handleLog)
	mux.HandleFunc("PUT /api/seen", b.handleSeen)
	mux.HandleFunc("PUT /api/brief", b.handleBrief)
	mux.HandleFunc("POST /api/brief/run", b.handleBriefRun)
	mux.HandleFunc("POST /api/pull", b.handlePull)
	mux.HandleFunc("POST /api/events/{name}", b.handleEvent)
	mux.HandleFunc("PUT /api/tasks/{id}", b.handleUpsert)
	mux.HandleFunc("DELETE /api/tasks/{id}", b.handleDelete)
	mux.HandleFunc("POST /api/tasks/{id}/combine", b.handleCombine)
	mux.HandleFunc("POST /api/tasks/{id}/notes", b.handleNote)
	mux.HandleFunc("POST /api/tasks/{id}/files", b.handleAttach)
	mux.HandleFunc("GET /api/tasks/{id}/files/{name}", b.handleFile)
	mux.HandleFunc("POST /api/tasks/{id}/act", b.handleAct)
	mux.HandleFunc("GET /api/tasks/{id}/diff", b.handleDiff)
	mux.HandleFunc("POST /api/tasks/{id}/ask", b.handleAsk)
	mux.HandleFunc("POST /api/tasks/{id}/answer", b.handleAnswer)
	mux.HandleFunc("POST /api/tasks/{id}/session", b.handleSessionHook)
	mux.HandleFunc("POST /mcp", b.handleMCP)
	mux.HandleFunc("GET /api/settings", b.handleSettings)
	mux.HandleFunc("PUT /api/settings", b.handleSaveSettings)
	mux.HandleFunc("PUT /api/keys/{name}", b.handleKey)
	return mux
}

func main() { //nolint:funlen // one setup step after another
	home, _ := os.UserHomeDir()
	confDir, _ := os.UserConfigDir()
	addr := env("HIRDMAN_ADDR", ":8787")
	path := env("HIRDMAN_STATE", filepath.Join(home, ".local", "state", "hirdman", "state.db"))
	confPath := env("HIRDMAN_CONFIG", filepath.Join(confDir, "hirdman", "config.toml"))
	conf, err := loadConfig(confPath)
	if err != nil {
		log.Fatal(err)
	}
	base := applyConfig(&conf)
	b := &Board{
		path:     path,
		home:     home,
		terminal: strings.Fields(os.Getenv("HIRDMAN_TERMINAL")),
		window:   os.Getenv("HIRDMAN_SESSION_IN") == "window",
		clean:    os.Getenv("HIRDMAN_CLEAN_MERGED") == "1",
		jira:     os.Getenv("HIRDMAN_JIRA_UPDATES") == "1",
		closed:   tilde(os.Getenv("HIRDMAN_CLOSED_PATH"), home),
		selfURL:  env("HIRDMAN_URL", "http://localhost"+addr),
		triage:   make(chan struct{}, 1),
		wake:     make(chan struct{}, 1),
		conf:     conf,
		confPath: confPath,
		env:      base,
		restart:  make(chan struct{}, 1),
	}
	if b.copyTmpl, err = copyTemplate(os.Getenv("HIRDMAN_CLOSED_TEMPLATE"), home); err != nil {
		log.Fatal(err)
	}
	if slices.Equal(b.terminal, []string{"wezterm"}) {
		b.terminal = nil
	}
	if b.ifaces, err = loadInterfaces(filepath.Join(filepath.Dir(confPath), "interfaces")); err != nil {
		log.Fatal(err)
	}
	if b.areas, err = b.checkConfig(&conf); err != nil {
		log.Fatalf("%s: %v", confPath, err)
	}
	if len(b.areas) == 0 {
		log.Printf("%s has no areas yet: add them on the settings page", confPath)
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		log.Fatal(err)
	}
	if err := b.load(); err != nil {
		log.Fatalf("load %s: %v", b.path, err)
	}
	b.logDir = filepath.Join(filepath.Dir(b.path), "log")
	if err := b.seedLog(); err != nil {
		log.Fatal(err)
	}
	b.failInterrupted()
	b.saveOrLog()
	go func() {
		for ; ; time.Sleep(time.Minute) {
			b.reapSessions()
			b.fireTriggers(false) // time and Jira status triggers; watchGitHub's polls fire branch ones
		}
	}()

	// HIRDMAN_ISSUE_KEY: the key pattern in the issue feeds (each area's feeds, unless its own keys) and GitHub notifications.
	keyRe := regexp.MustCompile(env("HIRDMAN_ISSUE_KEY", `\b[A-Z][A-Z0-9]+-\d+\b`))
	for i := range b.areas {
		a := &b.areas[i]
		for _, f := range a.Feeds {
			re, every := keyRe, cmp.Or(envDuration("HIRDMAN_JIRA_POLL"), 2*time.Minute)
			if f.Keys != "" {
				re = regexp.MustCompile(f.Keys) // checkConfig compiled it
			}
			go b.watchFeed(b.conf.MCP[f.MCP], a, f, re, every)
			log.Printf("watching %s for %s's issue updates every %s", f.id(), a.ID, every)
		}
	}
	// HIRDMAN_GITHUB_POLL: how often to read GitHub notifications (via gh) onto the tasks they are about; unset is off.
	go b.watchGitHub(keyRe, envDuration("HIRDMAN_GITHUB_POLL"))
	go b.scheduleBrief()
	for i := range b.areas {
		if a := &b.areas[i]; a.every > 0 && b.briefs(a) {
			log.Printf("briefing %s every %s", a.ID, a.every)
		}
	}

	b.serve(addr)
}

// serve answers until a saved setting asks for a restart; then the board runs itself again, the same process, with the
// service's env and the new config.toml.
func (b *Board) serve(addr string) {
	log.Printf("hirdman on %s, state %s, config %s", addr, b.path, b.confPath)
	srv := &http.Server{Addr: addr, Handler: b.routes(), ReadHeaderTimeout: 10 * time.Second}
	stopped := make(chan struct{})
	go func() {
		<-b.restart
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil { // lets the save's answer go out first
			log.Print(err)
		}
		close(stopped)
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-stopped
	b.mu.Lock() // no state write cut in half
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	log.Print("settings saved, restarting")
	envList := make([]string, 0, len(b.env))
	for k, v := range b.env {
		envList = append(envList, k+"="+v)
	}
	log.Fatal(syscall.Exec(exe, os.Args, envList)) //nolint:gosec // the board's own binary and argv
}

// Config is config.toml: the board's areas and its settings. Each setting has an env var, HIRDMAN_..., which wins over
// the file when set; see settings.
type Config struct {
	BriefEvery  string               `toml:"briefEvery,omitempty"`
	Pull        string               `toml:"pull,omitempty"`
	JiraPoll    string               `toml:"jiraPoll,omitempty"`
	GitHubPoll  string               `toml:"githubPoll,omitempty"`
	IssueKey    string               `toml:"issueKey,omitempty"`
	Terminal    string               `toml:"terminal,omitempty"`
	SessionIn   string               `toml:"sessionIn,omitempty"`
	CleanMerged string               `toml:"cleanMerged,omitempty"`
	JiraUpdates string               `toml:"jiraUpdates,omitempty"`
	ClosedPath  string               `toml:"closedPath,omitempty"`
	ClosedTmpl  string               `toml:"closedTemplate,omitempty"`
	IssueURL    string               `toml:"issueUrl,omitempty"`
	PRURL       string               `toml:"prUrl,omitempty"`
	URL         string               `toml:"url,omitempty"`
	MCP         map[string]MCPServer `toml:"mcp,omitempty"`
	Agents      map[string]Agent     `toml:"agents,omitempty"`
	Hosts       map[string]Host      `toml:"hosts,omitempty"`
	Use         Use                  `toml:"use,omitempty"`
	Decisions   map[string]Chain     `toml:"decisions,omitempty"`
	Areas       []Area               `toml:"areas"`
}

// settings is c's settings by their env var: the settings page's keys, and what the rest of the board reads.
func (c *Config) settings() map[string]*string {
	return map[string]*string{"HIRDMAN_BRIEF_EVERY": &c.BriefEvery, "HIRDMAN_PULL": &c.Pull, "HIRDMAN_JIRA_POLL": &c.JiraPoll, "HIRDMAN_GITHUB_POLL": &c.GitHubPoll,
		"HIRDMAN_ISSUE_KEY": &c.IssueKey, "HIRDMAN_TERMINAL": &c.Terminal,
		"HIRDMAN_SESSION_IN": &c.SessionIn, "HIRDMAN_CLEAN_MERGED": &c.CleanMerged, "HIRDMAN_JIRA_UPDATES": &c.JiraUpdates, "HIRDMAN_CLOSED_PATH": &c.ClosedPath, "HIRDMAN_CLOSED_TEMPLATE": &c.ClosedTmpl, "HIRDMAN_ISSUE_URL": &c.IssueURL,
		"HIRDMAN_PR_URL": &c.PRURL, "HIRDMAN_URL": &c.URL}
}

// loadConfig reads config.toml; no file is an empty config, which the settings page fills. An unknown key is refused,
// as a typo would otherwise read as unset.
func loadConfig(path string) (Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Config{}, nil
	case err != nil:
		return c, fmt.Errorf("loadConfig: %w", err)
	case len(md.Undecoded()) > 0:
		return c, fmt.Errorf("loadConfig: %s: unknown key %s", path, md.Undecoded()[0])
	}
	return c, nil
}

// applyConfig sets the env from c's settings the env doesn't set itself, before anything reads it, and returns the env from
// before.
func applyConfig(c *Config) (before map[string]string) {
	before = map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		before[k] = v
	}
	for k, v := range c.settings() {
		if before[k] == "" && *v != "" {
			if err := os.Setenv(k, *v); err != nil {
				log.Printf("applyConfig: %v", err)
			}
		}
	}
	return before
}

// handleSettings answers every setting as the board runs with it, and as the service's env has it; the areas as
// config.toml has them.
func (b *Board) handleSettings(w http.ResponseWriter, r *http.Request) {
	areas, err := json.Marshal(b.conf.Areas)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": fmt.Sprintf("handleSettings: %v", err)})
		return
	}
	now := map[string]string{"HIRDMAN_STATE": b.path, "HIRDMAN_CONFIG": b.confPath, "HIRDMAN_AREAS": string(areas)}
	env := map[string]string{"HIRDMAN_STATE": b.env["HIRDMAN_STATE"], "HIRDMAN_CONFIG": b.env["HIRDMAN_CONFIG"]}
	for k := range b.conf.settings() {
		now[k], env[k] = os.Getenv(k), b.env[k]
	}
	now["HIRDMAN_ADDR"], env["HIRDMAN_ADDR"] = os.Getenv("HIRDMAN_ADDR"), b.env["HIRDMAN_ADDR"]
	keys := map[string]bool{} // interface -> its key is in the keyring
	for name := range b.ifaces {
		if i := b.ifaces[name]; i.keyed() {
			_, err := keyringKey(name)
			keys[name] = err == nil
		}
	}
	writeJSON(w, 200, map[string]any{"settings": now, "env": env, "keys": keys})
}

// handleSaveSettings writes the settings and areas sent ({"HIRDMAN_...": value, "HIRDMAN_AREAS": a JSON list}) over
// config.toml's, then restarts the board. A value the board would refuse at start is refused here, or the restart would
// loop on it; so is a save while the agent runs headless, which the restart would cut off.
// shortcut: the file is written anew: its comments are lost and multi-line prompts come out as one escaped line; write it
// back with its own formatting once the page edits runs.
func (b *Board) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	c := b.conf
	set := c.settings()
	for k, v := range body {
		switch p, ok := set[k]; {
		case k == "HIRDMAN_AREAS":
			c.Areas = nil
			if err := json.Unmarshal([]byte(v), &c.Areas); err != nil {
				writeJSON(w, 400, map[string]string{"error": "HIRDMAN_AREAS: " + err.Error()})
				return
			}
		case !ok:
			writeJSON(w, 400, map[string]string{"error": "no setting " + k})
			return
		default:
			*p = strings.TrimSpace(v)
		}
	}
	if _, err := b.checkConfig(&c); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.headless() {
		writeJSON(w, 409, map[string]string{"error": "The agent is running a brief, a triage or a task; save once it ends"})
		return
	}
	if err := writeConfig(b.confPath, &c); err != nil {
		writeJSON(w, 500, map[string]string{"error": fmt.Sprintf("handleSaveSettings: %v", err)})
		return
	}
	writeJSON(w, 202, map[string]bool{"restarting": true})
	select {
	case b.restart <- struct{}{}:
	default:
	}
}

// writeConfig writes c to path, through a temporary file so a start never reads half of it.
func writeConfig(path string, c *Config) error {
	var data bytes.Buffer
	if err := toml.NewEncoder(&data).Encode(c); err != nil {
		return fmt.Errorf("writeConfig: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("writeConfig: %w", err)
	}
	if err := os.WriteFile(path+".tmp", data.Bytes(), 0o600); err != nil {
		return fmt.Errorf("writeConfig: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("writeConfig: %w", err)
	}
	return nil
}

// checkConfig refuses what main would stop on, or read as off without a word: a bad duration, key pattern, agent, MCP
// server, decision or area; it returns the areas parsed.
func (b *Board) checkConfig(c *Config) ([]Area, error) {
	for k, v := range map[string]string{"briefEvery": c.BriefEvery, "jiraPoll": c.JiraPoll, "githubPoll": c.GitHubPoll} {
		if _, err := time.ParseDuration(v); v != "" && err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
	}
	if _, err := parsePull(c.Pull); err != nil {
		return nil, err
	}
	if _, err := regexp.Compile(c.IssueKey); err != nil {
		return nil, fmt.Errorf("issueKey: %w", err)
	}
	if err := checkClosed(c, b.home); err != nil {
		return nil, err
	}
	if c.SessionIn != "" && c.SessionIn != "tab" && c.SessionIn != "window" {
		return nil, fmt.Errorf("sessionIn: %q, want tab or window", c.SessionIn)
	}
	for name, h := range c.Hosts {
		if !h.complete() {
			return nil, fmt.Errorf("hosts.%s: needs spawn, alive, send and kill", name)
		}
	}
	unknown := func(name string) bool {
		_, ok := c.Agents[name]
		_, def := defaultAgents[name]
		return name != "" && !ok && !def
	}
	uses := map[string]Use{"use": c.Use}
	for i := range c.Areas {
		a := &c.Areas[i]
		uses["areas "+a.ID+": use"] = a.Use
		for i, r := range a.Runs {
			uses[fmt.Sprintf("areas %s: run %d", a.ID, i+1)] = Use{Headless: r.Agent}
		}
	}
	for where, u := range uses {
		for _, name := range []string{u.Session, u.Headless, u.Decide} {
			if unknown(name) {
				return nil, fmt.Errorf("%s: no agent %q in [agents]", where, name)
			}
		}
	}
	if err := b.checkAgents(c, uses); err != nil {
		return nil, err
	}
	if err := checkDecisions(c); err != nil {
		return nil, err
	}
	areas, err := b.parseAreas(c.Areas)
	if err != nil {
		return nil, err
	}
	return areas, checkMCP(c, areas)
}

// checkAgents refuses an agent on an interface there is none of, and one a job uses whose interface can't do that job
// (an HTTP one only decides).
func (b *Board) checkAgents(c *Config, uses map[string]Use) error {
	for name, a := range c.Agents {
		if _, err := b.iface(&a); err != nil {
			return fmt.Errorf("agents.%s: %w", name, err)
		}
	}
	for where, u := range uses {
		for job, name := range map[string]string{"session": u.Session, "headless": u.Headless, "decide": u.Decide} {
			a, ok := c.Agents[name]
			if !ok {
				a = defaultAgents[name]
			}
			if i, err := b.iface(&a); name != "" && err == nil && !i.does(job) {
				return fmt.Errorf("%s: agent %q is on interface %s, which has no %s", where, name, cmp.Or(a.Interface, "claude-code"), job)
			}
		}
	}
	return nil
}

// checkDecisions refuses a [decisions] question or tier there is none of, and the agent tier for a question no agent takes.
func checkDecisions(c *Config) error {
	for q, ch := range c.Decisions {
		qu, ok := questions[q]
		if !ok {
			return fmt.Errorf("decisions: no question %q", q)
		}
		for _, tier := range ch.By {
			if tier != "parse" && tier != "model" && tier != "agent" || tier == "agent" && qu.agent == "" {
				return fmt.Errorf("decisions.%s: no tier %q", q, tier)
			}
		}
	}
	return nil
}

// checkMCP refuses an [mcp] server that is not a command or a url, a name of none, and a feed the board can't read.
func checkMCP(c *Config, areas []Area) error {
	for name, s := range c.MCP {
		if (s.Command == "") == (s.URL == "") {
			return fmt.Errorf("mcp.%s: want a command or a url", name)
		}
	}
	unknown := func(names []string) string {
		i := slices.IndexFunc(names, func(n string) bool { _, ok := c.MCP[n]; return !ok })
		if i < 0 {
			return ""
		}
		return names[i]
	}
	for i := range areas {
		a := &areas[i]
		if n := unknown(a.MCP); n != "" {
			return fmt.Errorf("%s: mcp: no server %q in [mcp]", a.ID, n)
		}
		for j, r := range a.Runs {
			if n := unknown(r.MCP); n != "" {
				return fmt.Errorf("%s: run %d: mcp: no server %q in [mcp]", a.ID, j+1, n)
			}
		}
		for j, f := range a.Feeds {
			if _, err := regexp.Compile(f.Keys); err != nil {
				return fmt.Errorf("%s: feed %d: keys: %w", a.ID, j+1, err)
			}
			// shortcut: mcpCall speaks stdio only; give it the streamable HTTP transport when a feed needs a url server.
			if c.MCP[f.MCP].Command == "" || f.Tool == "" {
				return fmt.Errorf("%s: feed %d: want a tool of an [mcp] server with a command", a.ID, j+1)
			}
		}
	}
	return nil
}

// headless says whether the agent runs without a session: a brief, a triage or a task's run. The caller holds b.mu.
func (b *Board) headless() bool {
	if len(b.triage) > 0 {
		return true
	}
	for _, j := range b.st.Briefs {
		if j.Status == "running" {
			return true
		}
	}
	for _, t := range b.st.Tasks {
		if t.Job != nil && t.Job.Status == "running" && t.Job.Session == "" {
			return true
		}
	}
	return false
}

// seedLog creates the week files on their first start, from the history the state already holds.
func (b *Board) seedLog() error {
	if _, err := os.Stat(b.logDir); !os.IsNotExist(err) {
		return nil
	}
	if err := os.MkdirAll(b.logDir, 0o700); err != nil {
		return fmt.Errorf("seedLog: %w", err)
	}
	var all []LogEntry
	for _, t := range b.st.Tasks {
		for _, e := range t.History {
			all = append(all, LogEntry{Entry: e, Task: t.ID, Title: t.Title, Area: t.Area})
		}
	}
	for _, e := range b.st.Log {
		all = append(all, LogEntry{Entry: e})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].At.Before(all[j].At) })
	for i := range all {
		b.archive(&all[i])
	}
	return nil
}
