package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ipalpha-dev/tooling/internal/ai"
	"github.com/ipalpha-dev/tooling/internal/catalog"
	"github.com/ipalpha-dev/tooling/internal/i18n"
	"github.com/ipalpha-dev/tooling/internal/sys"
	"github.com/ipalpha-dev/tooling/internal/ui"
)

// The Services Kids Windows label app is released through production's Services Kids API, as the developer's own admin
// session signed by ipalpha-agent (Touch ID): the zip goes to the project drive folder "App de etiquetas", becomes a
// pilot of one campus and is released to every campus at once.
const (
	printerAPI    = "https://services-kids.ipalpha.com.br/api"
	printerLogin  = printerAPI + "/auth/oauth/start"
	printerCsproj = "ServicesKids.Printer.App/ServicesKids.Printer.App.csproj"
	notesMaxRunes = 500
)

var csprojVersionRe = regexp.MustCompile(`(<Version>)([^<]*)(</Version>)`)

// PrinterRelease is one entry of GET /printer-releases.
type PrinterRelease struct {
	Version   string `json:"version"`
	Stage     string `json:"stage"`
	Withdrawn bool   `json:"withdrawn"`
	Current   bool   `json:"current"`
}

type printerReleasesView struct {
	Releases []PrinterRelease `json:"releases"`
}

type printerCampus struct {
	Key string `json:"key"`
}

type printerSettings struct {
	Campuses []printerCampus `json:"campuses"`
}

type printerUploadStart struct {
	ItemID    string `json:"itemId"`
	UploadURL string `json:"uploadUrl"`
}

type printerUploadBody struct {
	Version   string `json:"version"`
	SizeBytes int64  `json:"sizeBytes"`
}

type printerPublishBody struct {
	Version        string `json:"version"`
	ItemID         string `json:"itemId"`
	SHA256         string `json:"sha256"`
	Notes          string `json:"notes"`
	PilotCampusKey string `json:"pilotCampusKey"`
}

type agentStep struct {
	Method string `json:"method"`
	URL    string `json:"url"`
	Body   any    `json:"body,omitempty"`
}

type agentResult struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

type apiRefusal struct {
	Reason string `json:"reason"`
}

// PrinterState is what production holds: the current version for every campus, the newest live one and a campus key
// for the pilot step.
type PrinterState struct {
	Current string
	Newest  string
	Campus  string
}

// PrinterZip is the built release file.
type PrinterZip struct {
	Path   string
	SHA256 string
	Size   int64
}

func csprojPath(dir string) string { return filepath.Join(dir, filepath.FromSlash(printerCsproj)) }

// readCsprojVersion: the label app's <Version>, "" when the folder is not the label app.
func readCsprojVersion(dir string) string {
	data, err := os.ReadFile(csprojPath(dir))
	if err != nil {
		return ""
	}
	m := csprojVersionRe.FindStringSubmatch(string(data))
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[2])
}

func writeCsprojVersion(dir, version string) error {
	path := csprojPath(dir)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !csprojVersionRe.Match(data) {
		return fmt.Errorf("%s has no <Version>", printerCsproj)
	}
	replacement := []byte("${1}" + version + "${3}")
	out := csprojVersionRe.ReplaceAll(data, replacement)
	return os.WriteFile(path, out, 0o644)
}

// compareVersions orders two major.minor.patch versions (-1, 0, 1).
func compareVersions(a, b string) int {
	pa := semverRe.FindStringSubmatch(a)
	pb := semverRe.FindStringSubmatch(b)
	for i := 1; i <= 3 && pa != nil && pb != nil; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func agentBinary() (string, error) {
	if path, err := exec.LookPath("ipalpha-agent"); err == nil {
		return path, nil
	}
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".pi", "agent", "bin", "ipalpha-agent")
	if _, err := os.Stat(path); err != nil {
		return "", ui.NewProblem("ipalpha-agent", i18n.T("publish_printer_agent_missing"), i18n.T("publish_printer_fix_agent"))
	}
	return path, nil
}

// agentBatch runs the steps under one sign-in to Services Kids as admin (one Touch ID when a step writes, none for reads).
// Answers (which may hold presigned URLs) are read here and never written to the screen or the log.
func agentBatch(step string, steps []agentStep, reason string) ([]agentResult, error) {
	bin, err := agentBinary()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp("", "ipalpha-printer-*.json")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return nil, err
	}
	file.Close()
	cmd := exec.Command(bin, "app-batch", file.Name(), "--app-login", printerLogin, "--role", "admin",
		"--header", "X-Acting-Role: admin", "--header", "x-services-kids: 1", "--reason", reason)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(&stderr, ui.LogWriter())
	// Exit 2 (an answer >= 400) still prints the results; they are read below.
	_ = cmd.Run()
	errText := strings.TrimSpace(stderr.String())
	if strings.Contains(errText, "ipNotAllowed") {
		return nil, ui.NewProblem(step, i18n.T("publish_printer_off_home"), i18n.T("publish_printer_fix_home"))
	}
	var results []agentResult
	_ = json.Unmarshal(stdout.Bytes(), &results)
	if len(results) == 0 {
		tail := ui.Tail(errText, 4)
		return nil, &ui.Problem{Step: step, Cause: i18n.T("publish_printer_agent_failed"), Tail: tail}
	}
	last := results[len(results)-1]
	if last.Status >= 400 {
		var refusal apiRefusal
		_ = json.Unmarshal(last.Body, &refusal)
		return nil, ui.NewProblem(step, i18n.T("publish_printer_refused", last.Status, refusal.Reason))
	}
	return results, nil
}

// PrinterCheck reads production (read key, no Touch ID). With next set it fails unless next is newer than every live
// release. Off the allowed internet it fails before anything is committed or built.
func PrinterCheck(next string) (PrinterState, error) {
	step := i18n.T("publish_printer_check_step")
	listStep := agentStep{Method: "GET", URL: printerAPI + "/printer-releases"}
	settingsStep := agentStep{Method: "GET", URL: printerAPI + "/settings"}
	steps := []agentStep{listStep, settingsStep}
	reason := i18n.T("publish_printer_reason_read")
	results, err := agentBatch(step, steps, reason)
	if err != nil {
		return PrinterState{}, err
	}
	var list printerReleasesView
	var settings printerSettings
	if err := json.Unmarshal(results[0].Body, &list); err != nil {
		return PrinterState{}, ui.Wrap(step, err)
	}
	if err := json.Unmarshal(results[1].Body, &settings); err != nil {
		return PrinterState{}, ui.Wrap(step, err)
	}
	if len(settings.Campuses) == 0 {
		return PrinterState{}, ui.NewProblem(step, i18n.T("publish_printer_no_campus"))
	}
	state := PrinterState{Campus: settings.Campuses[0].Key}
	for _, r := range list.Releases {
		if r.Current {
			state.Current = r.Version
		}
		if !r.Withdrawn && state.Newest == "" {
			state.Newest = r.Version
		}
	}
	if next != "" && state.Newest != "" && compareVersions(next, state.Newest) <= 0 {
		return state, ui.NewProblem(step, i18n.T("publish_printer_not_newer", next, state.Newest))
	}
	return state, nil
}

func zipPath(dir, version string) string {
	return filepath.Join(dir, "dist", "services-kids-printer-"+version+".zip")
}

// PrinterBuild runs build.sh (tests first, then the self-contained win-x64 zip).
func PrinterBuild(dir, version string) (PrinterZip, error) {
	step := i18n.T("publish_printer_build_step", version)
	ui.Info(step)
	res := sys.Cmd{Dir: dir, Name: "sh", Args: []string{"build.sh", version}, Log: ui.LogWriter()}.Run()
	if res.Err != nil {
		cause := strings.Join(ui.Tail(res.Output, 1), "")
		return PrinterZip{}, &ui.Problem{Step: step, Cause: cause, Tail: ui.Tail(res.Output, 15)}
	}
	return printerZip(dir, version)
}

func printerZip(dir, version string) (PrinterZip, error) {
	path := zipPath(dir, version)
	file, err := os.Open(path)
	if err != nil {
		return PrinterZip{}, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return PrinterZip{}, err
	}
	sum := hash.Sum(nil)
	return PrinterZip{Path: path, SHA256: hex.EncodeToString(sum), Size: size}, nil
}

// putZip sends the zip to the presigned URL. Errors never carry the URL.
func putZip(uploadURL string, zip PrinterZip) error {
	file, err := os.Open(zip.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	req, err := http.NewRequest(http.MethodPut, uploadURL, file)
	if err != nil {
		return errors.New("bad upload address")
	}
	req.ContentLength = zip.Size
	req.Header.Set("Content-Type", "application/zip")
	client := http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return ue.Err
		}
		return errors.New("upload failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// PrinterShip uploads the built zip, publishes it and releases it to every campus, then checks it is the current one.
// Two Touch IDs: the upload start, then publish + release together.
func PrinterShip(dir, version, notes string) error {
	state, err := PrinterCheck(version)
	if err != nil {
		return err
	}
	zip, err := printerZip(dir, version)
	if err != nil {
		return ui.Wrap(i18n.T("publish_printer_build_step", version), err)
	}

	uploadStep := i18n.T("publish_printer_upload_step", version)
	startBody := printerUploadBody{Version: version, SizeBytes: zip.Size}
	start := agentStep{Method: "POST", URL: printerAPI + "/printer-releases/uploads", Body: startBody}
	startSteps := []agentStep{start}
	uploadReason := i18n.T("publish_printer_reason_upload", version)
	started, err := agentBatch(uploadStep, startSteps, uploadReason)
	if err != nil {
		return err
	}
	var upload printerUploadStart
	if err := json.Unmarshal(started[0].Body, &upload); err != nil || upload.UploadURL == "" {
		return ui.NewProblem(uploadStep, i18n.T("publish_printer_agent_failed"))
	}
	megabytes := zip.Size / (1 << 20)
	label := i18n.T("publish_printer_uploading", version, megabytes)
	var putErr error
	_ = ui.Spinner(label, func() error { putErr = putZip(upload.UploadURL, zip); return nil })
	if putErr != nil {
		return ui.NewProblem(uploadStep, i18n.T("publish_printer_put_failed", putErr.Error()))
	}

	releaseStep := i18n.T("publish_printer_release_step", version)
	body := printerPublishBody{Version: version, ItemID: upload.ItemID, SHA256: zip.SHA256, Notes: notes, PilotCampusKey: state.Campus}
	publishCall := agentStep{Method: "POST", URL: printerAPI + "/printer-releases", Body: body}
	promote := agentStep{Method: "POST", URL: printerAPI + "/printer-releases/" + version + "/promote"}
	releaseSteps := []agentStep{publishCall, promote}
	releaseReason := i18n.T("publish_printer_reason_release", version)
	if _, err := agentBatch(releaseStep, releaseSteps, releaseReason); err != nil {
		return err
	}

	after, err := PrinterCheck("")
	if err != nil {
		return err
	}
	if after.Current != version {
		return ui.NewProblem(i18n.T("publish_printer_verify_step"), i18n.T("publish_printer_not_current", version, after.Current))
	}
	ui.Done(i18n.T("publish_printer_done", version))
	return nil
}

// PrinterResume ships the version already committed and tagged (the upload or release failed after the push).
// Notes come from the annotated tag.
func PrinterResume(dir string) error {
	version := CurrentVersion(dir)
	notes, _ := sys.Git(dir, "tag", "-l", "--format=%(contents)", "v"+version)
	if _, err := os.Stat(zipPath(dir, version)); err != nil {
		if _, err := PrinterBuild(dir, version); err != nil {
			return err
		}
	}
	return PrinterShip(dir, version, strings.TrimSpace(notes))
}

const notesPrompt = `Write the release notes of a new version of the Services Kids label printer app, for the church volunteers who run the printer PCs. They appear on the app's "Nova versão disponível" banner.
Brazilian Portuguese, plain everyday words, one or two short sentences saying what changes for them. No code, file, class or technical names, no version number. At most 300 characters.
Reply with the notes text only.`

// PrinterNotes asks the AI for the release notes from the same context as the version decision.
func PrinterNotes(r catalog.Repo, dir string, cfg ai.Config) (string, error) {
	ctx := context(dir, r)
	reply, err := ai.Ask(cfg, notesPrompt+"\n\n"+ctx)
	if err != nil {
		return "", err
	}
	notes := CleanNotes(reply)
	if notes == "" {
		return "", &ai.Error{Engine: cfg.CLI, Detail: i18n.T("ai_empty_reply"), Hint: i18n.T("ai_hint_model")}
	}
	return notes, nil
}

// CleanNotes keeps one line of text: no code fences or wrapping quotes, at most 500 characters.
func CleanNotes(reply string) string {
	var lines []string
	for _, l := range strings.Split(reply, "\n") {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "```") {
			continue
		}
		lines = append(lines, trimmed)
	}
	joined := strings.Join(lines, " ")
	text := strings.Join(strings.Fields(joined), " ")
	text = strings.Trim(text, `"“”`)
	runes := []rune(text)
	if len(runes) > notesMaxRunes {
		text = string(runes[:notesMaxRunes])
	}
	return text
}
