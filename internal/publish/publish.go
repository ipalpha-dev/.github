// Package publish is ./publish: pick the changed repositories, let the configured AI propose the
// semver bump and commit message (or type them when the AI is unavailable), then commit, tag
// libraries, push, publish libraries to npm, build images and bump deployment.
package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ipalpha-dev/tooling/internal/ai"
	"github.com/ipalpha-dev/tooling/internal/catalog"
	"github.com/ipalpha-dev/tooling/internal/envfile"
	"github.com/ipalpha-dev/tooling/internal/i18n"
	"github.com/ipalpha-dev/tooling/internal/repos"
	"github.com/ipalpha-dev/tooling/internal/sys"
	"github.com/ipalpha-dev/tooling/internal/ui"
	"github.com/ipalpha-dev/tooling/internal/workspace"
)

// Options of a release run.
type Options struct {
	DryRun  bool
	Folder  string
	CI      bool // TeamCity builds the images: skip local docker build/push
	Yes     bool
	AI      ai.Config
	Message string
	Track   string // Google Play track of phone app releases
}

// Plan for one repository.
type Plan struct {
	Repo    catalog.Repo
	Dir     string
	Current string
	Next    string
	Bump    string
	Message string
	Reason  string
	Source  string // ai | cache | manual
	Changed int
	Notes   string // release notes of the label app (shown on the PCs' update banner)
	Store   StoreNotes
	Track   string // Google Play track of a phone app release
}

// CurrentVersion reads package.json version (else the last v* tag).
func CurrentVersion(dir string) string {
	if data, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		var pkg struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(data, &pkg) == nil && pkg.Version != "" {
			return pkg.Version
		}
		return "0.0.0"
	}
	if v := readVersionFile(dir); v != "" {
		return v
	}
	if v, ok := readPubspec(dir); ok {
		return v.Name
	}
	if v := readCsprojVersion(dir); v != "" {
		return v
	}
	if tag, err := sys.Git(dir, "describe", "--tags", "--abbrev=0"); err == nil {
		return strings.TrimPrefix(tag, "v")
	}
	return "0.0.0"
}

var semverRe = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)

// Bump a version.
func Bump(v, kind string) string {
	m := semverRe.FindStringSubmatch(v)
	if m == nil {
		m = []string{"", "0", "0", "0"}
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	c, _ := strconv.Atoi(m[3])
	switch kind {
	case "major":
		return fmt.Sprintf("%d.0.0", a+1)
	case "minor":
		return fmt.Sprintf("%d.%d.0", a, b+1)
	case "patch":
		return fmt.Sprintf("%d.%d.%d", a, b, c+1)
	}
	return v
}

func lastTag(dir string) string {
	t, err := sys.Git(dir, "describe", "--tags", "--abbrev=0", "--match", "v*")
	if err != nil {
		return ""
	}
	return t
}

var releaseSubjectRe = regexp.MustCompile(`^chore: release (\d+\.\d+\.\d+)`)

// baseline is the last published point: the newer of the nearest v* tag and the newest "chore: release X" commit
// that ./publish itself wrote (image repos are tagged by CI only once they reach production, so a release can be
// newer than every tag; a history rewrite drops tags). ref is empty when neither exists; version is the version that
// baseline carries.
func baseline(dir string) (ref, version string) {
	tag := lastTag(dir)
	sha, released := lastReleaseCommit(dir)
	if tag == "" {
		return sha, released
	}
	// The release commit wins when it comes after the tag (the tag is its ancestor and points elsewhere).
	newer := sha != "" && sys.GitOK(dir, "merge-base", "--is-ancestor", tag, sha) && !sys.GitOK(dir, "merge-base", "--is-ancestor", sha, tag)
	if newer {
		return sha, released
	}
	return tag, strings.TrimPrefix(tag, "v")
}

// lastReleaseCommit is the newest "chore: release X" commit in the last 50 releases, and its version. A repository
// whose version moved inside another commit (not a "chore: release" one) answers the commit that set the current
// package.json version, when it is newer.
func lastReleaseCommit(dir string) (sha, version string) {
	out, _ := sys.Git(dir, "log", "--format=%H %s", "--grep=^chore: release [0-9]", "-n", "50")
	for _, l := range strings.Split(out, "\n") {
		ref, subject, ok := strings.Cut(l, " ")
		if !ok {
			continue
		}
		if m := releaseSubjectRe.FindStringSubmatch(subject); m != nil {
			sha, version = ref, m[1]
			break
		}
	}
	current := CurrentVersion(dir)
	if current == "" || current == version {
		return sha, version
	}
	set, _ := sys.Git(dir, "log", "-n", "1", "--format=%H", "-S", `"version": "`+current+`"`, "--", "package.json")
	if set == "" {
		return sha, version
	}
	if sha == "" || sys.GitOK(dir, "merge-base", "--is-ancestor", sha, set) {
		return set, current
	}
	return sha, version
}

// Dirty: uncommitted changes, or commits since the last release baseline whose version was not bumped yet
// (a bumped-but-not-deployed repo is already marked; nothing more to publish).
func Dirty(dir string) bool {
	if !repos.IsGit(dir) {
		return false
	}
	if st, _ := sys.Git(dir, "status", "--porcelain"); st != "" {
		return true
	}
	ref, version := baseline(dir)
	if ref == "" {
		return true
	}
	if log, _ := sys.Git(dir, "log", "--oneline", ref+"..HEAD"); log == "" {
		return false
	}
	return CurrentVersion(dir) == version
}

// DirtyRepos lists publishable repositories with changes.
func DirtyRepos(w *workspace.Workspace) []catalog.Repo {
	var out []catalog.Repo
	for _, r := range catalog.Repos {
		if r.Publishable() && Dirty(r.Path(w.Root)) {
			out = append(out, r)
		}
	}
	return out
}

func changedFiles(dir string) []string {
	var files []string
	st, _ := sys.Git(dir, "status", "--porcelain")
	for _, l := range strings.Split(st, "\n") {
		if len(l) > 3 {
			f := l[3:]
			if i := strings.Index(f, " -> "); i >= 0 {
				f = f[i+4:]
			}
			files = append(files, strings.Trim(f, `"`))
		}
	}
	if len(files) == 0 {
		if tag, _ := baseline(dir); tag != "" {
			out, _ := sys.Git(dir, "diff", "--name-only", tag+"..HEAD")
			for _, f := range strings.Split(out, "\n") {
				if f != "" {
					files = append(files, f)
				}
			}
		}
	}
	return files
}

var breakingSubjectRe = regexp.MustCompile(`^[a-z]+(\([^)]*\))?!:`)

// BreakingMarker returns the first commit since the last release that carries a conventional-commit
// breaking marker ("type!:" or a "BREAKING CHANGE" footer) as "<sha> <subject>", or "".
func BreakingMarker(dir string) string {
	ref, _ := baseline(dir)
	if ref == "" {
		return ""
	}
	out, _ := sys.Git(dir, "log", "--no-merges", "--format=%h%x1f%s%x1f%b%x1e", ref+"..HEAD")
	for _, rec := range strings.Split(out, "\x1e") {
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), "\x1f", 3)
		if len(f) < 3 {
			continue
		}
		if breakingSubjectRe.MatchString(f[1]) || strings.Contains(f[2], "BREAKING CHANGE") || strings.Contains(f[2], "BREAKING-CHANGE") {
			return f[0] + " " + f[1]
		}
	}
	return ""
}

// CapMajor: a major bump needs an explicit breaking marker in the commits; the AI's judgement alone
// only reaches minor.
func CapMajor(dir, bump string) string {
	if bump == "major" && BreakingMarker(dir) == "" {
		return "minor"
	}
	return bump
}

// Clamp: docs-only changes never bump the version.
func Clamp(files []string, bump string) string {
	if len(files) == 0 {
		return bump
	}
	for _, f := range files {
		low := strings.ToLower(f)
		if strings.HasSuffix(low, ".md") || strings.HasPrefix(f, "docs/") || strings.HasSuffix(low, ".txt") || strings.HasPrefix(f, "LICENSE") {
			continue
		}
		return bump
	}
	return "none"
}

func context(dir string, r catalog.Repo) string {
	st, _ := sys.Git(dir, "status", "--porcelain")
	stat, _ := sys.Git(dir, "diff", "--stat", "HEAD")
	var since string
	var commits string
	if tag, _ := baseline(dir); tag != "" {
		since, _ = sys.Git(dir, "diff", "--stat", tag+"..HEAD")
		commits, _ = sys.Git(dir, "log", "--no-merges", "--format=%h %s", "-n", "60", tag+"..HEAD")
	}
	log, _ := sys.Git(dir, "log", "--oneline", "-8")
	if commits != "" {
		log += "\n\ncommits since the last release (" + fmt.Sprint(len(strings.Split(commits, "\n"))) + "):\n" + commits
	}
	diff, _ := sys.Git(dir, "diff", "HEAD", "--unified=1", "--", ".", ":(exclude)package-lock.json")
	if len(diff) > 12000 {
		diff = diff[:12000] + "\n… (diff truncated)"
	}
	return fmt.Sprintf("Repository: %s (current version %s)\n\ngit status:\n%s\n\ngit diff --stat (working tree):\n%s\n\nchanges since last release tag:\n%s\n\nrecent commits:\n%s\n\ndiff excerpt:\n%s",
		r.Name, CurrentVersion(dir), st, tailLines(stat, 20), tailLines(since, 20), log, diff)
}

func tailLines(s string, n int) string { return strings.Join(ui.Tail(s, n), "\n") }

const systemPrompt = `You are a release assistant for a TypeScript/NestJS + React monorepo. Given a repository's git status, diff stat, diff excerpt and recent commits, pick the semantic version bump (none for docs-only, patch for fixes, minor for new backwards-compatible features, major for breaking API changes) and write a one-line commit message (English, conventional-commit style, imperative mood, at most 72 characters).
Respond with JSON only: {"reason": "<one sentence>", "bump": "none|patch|minor|major", "message": "<commit message>"}`

func cacheDir(w *workspace.Workspace) string { return filepath.Join(w.StateDir(), "publish-cache") }

// Decide asks the AI (cached by the exact context) and returns the decision.
func Decide(w *workspace.Workspace, r catalog.Repo, dir string, cfg ai.Config) (ai.Decision, string, error) {
	ctx := context(dir, r)
	sum := sha256.Sum256([]byte(cfg.Label() + "\x00" + ctx))
	key := hex.EncodeToString(sum[:])[:24]
	path := filepath.Join(cacheDir(w), r.Name+"-"+key+".json")
	if data, err := os.ReadFile(path); err == nil {
		var d ai.Decision
		if json.Unmarshal(data, &d) == nil && d.Bump != "" {
			return d, "cache", nil
		}
	}
	reply, err := ai.Ask(cfg, systemPrompt+"\n\n"+ctx)
	if err != nil {
		return ai.Decision{}, "", err
	}
	d, err := ai.ParseDecision(reply)
	if err != nil {
		return ai.Decision{}, "", &ai.Error{Engine: cfg.CLI, Detail: err.Error() + ": " + firstN(reply, 200), Hint: i18n.T("ai_hint_model")}
	}
	data, _ := json.Marshal(d)
	_ = os.MkdirAll(cacheDir(w), 0o755)
	_ = os.WriteFile(path, data, 0o644)
	return d, "ai", nil
}

func firstN(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// ClearCache removes cached decisions.
func ClearCache(w *workspace.Workspace) error { return os.RemoveAll(cacheDir(w)) }

// Manual asks the developer for the bump and message (AI unavailable).
func Manual(r catalog.Repo, current string, files []string) (ai.Decision, error) {
	def := "patch"
	if Clamp(files, "patch") == "none" {
		def = "none"
	}
	bump, err := ui.Select(i18n.T("publish_manual_bump", r.Name), i18n.T("publish_manual_bump_desc", current), []ui.Option{
		{Value: "patch", Label: "patch", Hint: Bump(current, "patch") + " · " + i18n.T("publish_bump_patch")},
		{Value: "minor", Label: "minor", Hint: Bump(current, "minor") + " · " + i18n.T("publish_bump_minor")},
		{Value: "major", Label: "major", Hint: Bump(current, "major") + " · " + i18n.T("publish_bump_major")},
		{Value: "none", Label: "none", Hint: i18n.T("publish_bump_none")},
	}, def)
	if err != nil {
		return ai.Decision{}, err
	}
	msg, err := ui.Input(i18n.T("publish_manual_message", r.Name), i18n.T("publish_manual_message_desc"), "", func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New(i18n.T("publish_message_required"))
		}
		return nil
	})
	if err != nil {
		return ai.Decision{}, err
	}
	return ai.Decision{Reason: i18n.T("publish_manual_reason"), Bump: bump, Message: msg}, nil
}

// MongoGuard refuses a backend that needs a Mongo replica set when its production Mongo is standalone. The rule lives in
// deployment (scripts/ci/mongo-guard.sh), where the TeamCity image builds run it too.
func MongoGuard(w *workspace.Workspace, r catalog.Repo, dir string) error {
	script := filepath.Join(w.Repo("deployment"), "scripts", "ci", "mongo-guard.sh")
	if _, err := os.Stat(script); err != nil || !r.IsBackend() {
		return nil
	}
	res := (sys.Cmd{Name: "bash", Args: []string{script, r.Name, dir}, Log: ui.LogWriter()}).Run()
	if res.Err != nil {
		tail := ui.Tail(res.Output, 8)
		return &ui.Problem{Step: i18n.T("publish_mongo_step", r.Name), Cause: i18n.T("publish_mongo_failed"), Tail: tail}
	}
	return nil
}

// Preflight fetches every repo the run touches and fast-forwards when applying. Diverged history fails.
func Preflight(dirs []string, apply bool) error {
	var problems []string
	for _, dir := range dirs {
		if !repos.IsGit(dir) {
			continue
		}
		up, err := sys.Git(dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
		if err != nil || up == "" {
			continue
		}
		ui.Info(i18n.T("publish_fetching", filepath.Base(dir)))
		if res := (sys.Cmd{Name: "git", Args: []string{"-C", dir, "fetch", "--quiet"}, Env: []string{"GIT_TERMINAL_PROMPT=0"}}).Run(); res.Err != nil {
			problems = append(problems, filepath.Base(dir)+": "+i18n.T("repos_fetch_failed")+" ("+strings.Join(ui.Tail(res.Output, 1), "")+")")
			continue
		}
		counts, _ := sys.Git(dir, "rev-list", "--left-right", "--count", "HEAD..."+up)
		f := strings.Fields(counts)
		if len(f) != 2 {
			continue
		}
		ahead, _ := strconv.Atoi(f[0])
		behind, _ := strconv.Atoi(f[1])
		if behind == 0 {
			continue
		}
		if ahead > 0 {
			problems = append(problems, i18n.T("publish_diverged", filepath.Base(dir), ahead, behind))
			continue
		}
		if !apply {
			continue
		}
		if st, _ := sys.Git(dir, "status", "--porcelain", "--untracked-files=no"); st != "" {
			if res := (sys.Cmd{Name: "git", Args: []string{"-C", dir, "pull", "--ff-only", "--autostash", "--quiet"}}).Run(); res.Err != nil {
				problems = append(problems, filepath.Base(dir)+": "+strings.Join(ui.Tail(res.Output, 2), " "))
			}
			continue
		}
		if res := (sys.Cmd{Name: "git", Args: []string{"-C", dir, "merge", "--ff-only", "--quiet", up}}).Run(); res.Err != nil {
			problems = append(problems, filepath.Base(dir)+": "+strings.Join(ui.Tail(res.Output, 2), " "))
		}
	}
	if len(problems) > 0 {
		return &ui.Problem{Step: i18n.T("publish_preflight_step"), Cause: i18n.T("publish_preflight_failed"), Tail: problems,
			Fix: []string{i18n.T("publish_fix_diverged")}}
	}
	return nil
}

// readVersionFile: the one-line VERSION file of a repo without package.json (Go services).
func readVersionFile(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "VERSION"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// SetVersion writes package.json and package-lock.json versions, preserving formatting.
func SetVersion(dir, version string) error {
	re := regexp.MustCompile(`("version"\s*:\s*")[^"]*(")`)
	pj := filepath.Join(dir, "package.json")
	data, err := os.ReadFile(pj)
	if err != nil {
		if _, verr := os.Stat(filepath.Join(dir, "VERSION")); verr == nil {
			return os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version+"\n"), 0o644)
		}
		if readCsprojVersion(dir) != "" {
			return writeCsprojVersion(dir, version)
		}
		return nil
	}
	loc := re.FindIndex(data)
	if loc == nil {
		return fmt.Errorf("package.json has no version field")
	}
	out := append([]byte{}, data[:loc[0]]...)
	out = append(out, re.ReplaceAll(data[loc[0]:loc[1]], []byte("${1}"+version+"${2}"))...)
	out = append(out, data[loc[1]:]...)
	if err := os.WriteFile(pj, out, 0o644); err != nil {
		return err
	}
	lock := filepath.Join(dir, "package-lock.json")
	ldata, err := os.ReadFile(lock)
	if err != nil {
		return nil
	}
	return os.WriteFile(lock, SetLockVersion(ldata, version), 0o644)
}

// SetLockVersion changes only the root "version" and packages[""].version of a package-lock.json,
// keeping its exact formatting (dependency versions are never touched).
func SetLockVersion(data []byte, version string) []byte {
	re := regexp.MustCompile(`("version"\s*:\s*")[^"]*(")`)
	text := string(data)
	pkgs := strings.Index(text, `"packages"`)
	if pkgs < 0 {
		pkgs = len(text)
	}
	if loc := re.FindStringIndex(text[:pkgs]); loc != nil {
		text = text[:loc[0]] + re.ReplaceAllString(text[loc[0]:loc[1]], "${1}"+version+"${2}") + text[loc[1]:]
	}
	pkgs = strings.Index(text, `"packages"`)
	if pkgs < 0 {
		return []byte(text)
	}
	root := regexp.MustCompile(`""\s*:\s*\{`).FindStringIndex(text[pkgs:])
	if root == nil {
		return []byte(text)
	}
	start := pkgs + root[1]
	end := strings.Index(text[start:], "}")
	if end < 0 {
		return []byte(text)
	}
	block := text[start : start+end]
	if loc := re.FindStringIndex(block); loc != nil {
		block = block[:loc[0]] + re.ReplaceAllString(block[loc[0]:loc[1]], "${1}"+version+"${2}") + block[loc[1]:]
	}
	return []byte(text[:start] + block + text[start+end:])
}

func git(dir string, args ...string) error {
	res := sys.Cmd{Name: "git", Args: append([]string{"-C", dir}, args...), Log: ui.LogWriter()}.Run()
	if res.Err != nil {
		return &ui.Problem{Step: "git " + strings.Join(args, " ") + " (" + filepath.Base(dir) + ")", Cause: strings.Join(ui.Tail(res.Output, 1), ""), Tail: ui.Tail(res.Output, 8)}
	}
	return nil
}

// Apply commits, tags, pushes and ships one repository.
func Apply(w *workspace.Workspace, p Plan, ciMode bool) error {
	dir := p.Dir

	if p.Bump != "none" {
		if err := SetVersion(dir, p.Next); err != nil {
			return ui.Wrap(i18n.T("publish_version_step", p.Repo.Name), err)
		}
	}
	printer := p.Repo.Kind == catalog.KindPrinter && p.Bump != "none"
	mobile := p.Repo.Kind == catalog.KindMobile && p.Bump != "none"
	// The label app is built (tests included) before anything is committed: a failing build pushes nothing.
	if printer {
		if _, err := PrinterBuild(dir, p.Next); err != nil {
			// Back to the published version, so the next run bumps from it again.
			_ = SetVersion(dir, p.Current)
			return err
		}
	}
	// A phone app takes the next build number and is built for both stores before anything is committed.
	if mobile {
		before, _ := readPubspec(dir)
		next := PubspecVersion{Name: p.Next, Build: before.Build + 1}
		if err := SetPubspecVersion(dir, next); err != nil {
			return ui.Wrap(i18n.T("publish_version_step", p.Repo.Name), err)
		}
		if err := MobileBuild(dir); err != nil {
			_ = SetPubspecVersion(dir, before)
			return err
		}
	}
	if err := git(dir, "add", "-A"); err != nil {
		return err
	}
	if staged, _ := sys.Git(dir, "diff", "--cached", "--name-only"); staged != "" {
		for _, f := range strings.Split(staged, "\n") {
			if filepath.Base(f) == ".env" {
				_ = git(dir, "reset", "-q", "--", f)
				return ui.NewProblem(i18n.T("publish_commit_step", p.Repo.Name), i18n.T("publish_env_staged", f), i18n.T("publish_fix_gitignore"))
			}
		}
		if err := git(dir, "commit", "-q", "-m", p.Message); err != nil {
			return err
		}
	}
	if printer {
		// Annotated: the tag keeps the notes, so --resume can ship the same release again.
		if err := git(dir, "tag", "-a", "v"+p.Next, "-m", p.Notes); err != nil {
			return err
		}
	} else if mobile {
		if err := git(dir, "tag", "-a", "v"+p.Next, "-m", NotesTag(p.Store)); err != nil {
			return err
		}
	} else if p.Bump != "none" && p.Repo.TagsLocally() {
		if err := git(dir, "tag", "v"+p.Next); err != nil {
			return err
		}
	}
	if err := git(dir, "push", "--set-upstream", "origin", "HEAD"); err != nil {
		return err
	}
	if p.Bump != "none" && p.Repo.TagsLocally() {
		if err := git(dir, "push", "origin", "v"+p.Next); err != nil {
			return err
		}
	}
	if p.Bump == "none" {
		return nil
	}
	switch {
	case p.Repo.Kind == catalog.KindLibrary:
		return NpmPublish(p.Repo.Name, p.Next)
	case printer:
		return PrinterShip(dir, p.Next, p.Notes)
	case mobile:
		return MobileShip(dir, p.Store, p.Track)
	}
	if !ciMode {
		if err := BuildImage(w, p.Repo, p.Next, dir); err != nil {
			return err
		}
	} else if p.Repo.IsAppImage() {
		ui.Info(i18n.T("publish_app_ci", p.Repo.Name, AppBuildURL(p.Repo)))
	}
	return BumpDeployment(w, p.Repo, p.Next)
}

// TeamCityURL is the project's CI. Libraries reach npm only from there (no GitHub Actions).
const TeamCityURL = "https://devops.kevyn.com.br"

// NpmBuildURL is the TeamCity build that publishes a library: "<lib> — Publish to npm" in
// Ip Alpha / Core (deployment/.teamcity/settings.kts), triggered by the library's v<version> tags.
func NpmBuildURL(name string) string {
	short := ""
	for _, part := range strings.Split(name, "-") {
		if part != "" {
			short += strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return TeamCityURL + "/buildConfiguration/IpAlpha_Core_" + short + "_Publish"
}

// NpmPublish: the v<version> tag is already on origin; TeamCity publishes it to npm. Nothing runs
// here, so a release needs no npm login, token or one-time password on the developer's machine.
func NpmPublish(name, version string) error {
	ui.Info(i18n.T("publish_npm_teamcity", name, version, NpmBuildURL(name)))
	return nil
}

// imagePlatform is the cluster's architecture; images are built for it from any machine.
const imagePlatform = "linux/amd64"

// BuildContext is the folder a repository's Dockerfile is written against: core/ for core services,
// the workspace root for ministry apps (they need core/shared-js), the repository itself for optional apps and app API/web pairs.
func BuildContext(root string, r catalog.Repo, dir string) string {
	switch {
	case r.Kind == catalog.KindOptional, r.App != "" && (r.Kind == catalog.KindAPI || r.Kind == catalog.KindWeb):
		return dir
	case r.App != "":
		return root
	default:
		return filepath.Join(root, "core")
	}
}

// ImageName is the registry repository (no tag) of a repository's image: <registry>/<name> for core,
// <registry root>/apps/<app>/<image> for apps outside core (registry root = the registry without its /core).
func ImageName(w *workspace.Workspace, r catalog.Repo) string {
	if r.IsAppImage() {
		return strings.TrimSuffix(w.Settings.Registry, "/core") + "/apps/" + r.App + "/" + r.Image
	}
	if r.App != "" && (r.Kind == catalog.KindAPI || r.Kind == catalog.KindWeb) {
		return strings.TrimSuffix(w.Settings.Registry, "/core") + "/apps/" + r.App + "/" + r.Name
	}
	return w.Settings.Registry + "/" + r.Name
}

// AppBuildURL is the TeamCity build configuration of an app image (IpAlpha_AcampaKids_Backend_Build). ./publish --ci
// only points to it: the push starts no build (no VCS trigger); the manual app Deploy builds the image.
func AppBuildURL(r catalog.Repo) string {
	return TeamCityURL + "/buildConfiguration/IpAlpha_" + pascal(r.App) + "_" + pascal(r.Image) + "_Build"
}

func pascal(s string) string {
	out := ""
	for _, part := range strings.Split(s, "-") {
		if part != "" {
			out += strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return out
}

// BuildImage builds (for the cluster's platform) and pushes <registry>/<repo>:<version> with Docker or Apple container.
func BuildImage(w *workspace.Workspace, r catalog.Repo, version, dir string) error {
	if !r.HasImage() {
		return nil
	}
	dockerfile := filepath.Join(dir, "Dockerfile")
	if _, err := os.Stat(dockerfile); err != nil {
		ui.Info(r.Name + ": " + i18n.T("publish_no_dockerfile"))
		return nil
	}
	image := ImageName(w, r) + ":" + version
	registryHost := strings.SplitN(w.Settings.Registry, "/", 2)[0]
	context := BuildContext(w.Root, r, dir)
	var build, push []string
	switch {
	case sys.Has("docker"):
		build = []string{"docker", "build", "--platform", imagePlatform, "-f", dockerfile, "-t", image, context}
		push = []string{"docker", "push", image}
	case sys.Has("container"):
		build = []string{"container", "build", "--platform", imagePlatform, "--file", dockerfile, "--tag", image, context}
		push = []string{"container", "image", "push", image}
	default:
		return ui.NewProblem(i18n.T("publish_image_step", image), i18n.T("infra_no_runtime"), i18n.T("infra_fix_install_docker"))
	}
	ui.Info(i18n.T("publish_building", image))
	if res := (sys.Cmd{Name: build[0], Args: build[1:], Log: ui.LogWriter()}).Run(); res.Err != nil {
		return &ui.Problem{Step: i18n.T("publish_image_step", image), Cause: strings.Join(ui.Tail(res.Output, 1), ""), Tail: ui.Tail(res.Output, 15)}
	}
	if res := (sys.Cmd{Name: push[0], Args: push[1:], Log: ui.LogWriter()}).Run(); res.Err != nil {
		return &ui.Problem{Step: i18n.T("publish_push_step", image), Cause: strings.Join(ui.Tail(res.Output, 1), ""), Tail: ui.Tail(res.Output, 8),
			Fix: []string{push[0] + " login " + registryHost}}
	}
	return nil
}

// deploymentBranch is the branch the cluster deploys from.
const deploymentBranch = "master"

// BumpDeployment rewrites <registry>/<repo>:<tag> in deployment YAML on origin/master and pushes it there.
// It works in a temporary worktree, so the local deployment checkout (its branch and uncommitted work) is untouched.
func BumpDeployment(w *workspace.Workspace, r catalog.Repo, version string) error {
	repo := r.Name
	dep := w.Repo("deployment")
	if !repos.IsGit(dep) {
		ui.Warning(i18n.T("publish_deployment_missing"))
		return nil
	}
	if err := git(dep, "fetch", "-q", "origin", deploymentBranch); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "ipalpha-deployment-")
	if err != nil {
		return err
	}
	_ = os.Remove(tmp)
	if err := git(dep, "worktree", "add", "-q", "--detach", tmp, "origin/"+deploymentBranch); err != nil {
		return err
	}
	defer func() { _ = git(dep, "worktree", "remove", "--force", tmp) }()

	changed := RewriteImageTags(tmp, ImageName(w, r)+":", version)
	if len(changed) == 0 {
		return nil
	}
	if err := git(tmp, append([]string{"add", "--"}, changed...)...); err != nil {
		return err
	}
	if sys.GitOK(tmp, "diff", "--cached", "--quiet") {
		return nil
	}
	if err := git(tmp, "commit", "-q", "-m", "bump "+repo+" to "+version); err != nil {
		return err
	}
	return git(tmp, "push", "origin", "HEAD:refs/heads/"+deploymentBranch)
}

// RewriteImageTags sets every <prefix><tag> in the YAML files under dir to <prefix><version>; it returns the changed files.
func RewriteImageTags(dir, prefix, version string) []string {
	re := regexp.MustCompile(regexp.QuoteMeta(prefix) + `[^\s"'@]*(@sha256:[0-9a-f]+)?`)
	var changed []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(p); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(data), prefix) {
			return nil
		}
		out := re.ReplaceAll(data, []byte(prefix+version))
		if string(out) != string(data) {
			if os.WriteFile(p, out, 0o644) == nil {
				rel, _ := filepath.Rel(dir, p)
				changed = append(changed, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return changed
}

// LoadAI reads the AI configuration of a workspace (flags override).
func LoadAI(w *workspace.Workspace, engine, model string) ai.Config {
	cfg := ai.Config{CLI: w.Settings.AICLI, Model: w.Settings.AIModel, Command: w.Settings.AICommand}
	if engine != "" {
		cfg.CLI = engine
		if engine != w.Settings.AICLI {
			cfg.Model = ""
		}
	}
	if model != "" {
		cfg.Model = model
	}
	return cfg
}

// ReadFeatureSlug returns the slug of a feature workspace (empty for the main one).
func ReadFeatureSlug(w *workspace.Workspace) string {
	return envfile.Read(filepath.Join(w.Dir(), "feature.env"))["slug"]
}
