package publish

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ipalpha-dev/tooling/internal/ai"
	"github.com/ipalpha-dev/tooling/internal/catalog"
	"github.com/ipalpha-dev/tooling/internal/i18n"
	"github.com/ipalpha-dev/tooling/internal/sys"
	"github.com/ipalpha-dev/tooling/internal/ui"
)

// Phone apps (kids-app, services-kids-app) are released from Kevyn's Mac: ./publish sets the pubspec version and the next
// build number, builds the iPhone archive and the Android bundle with the production settings in release.json, commits,
// tags v<version> and pushes, then uploads the iPhone build to TestFlight (never sent for review) and the bundle to a
// Google Play track (production by default, which Google reviews before people get it).
// The Mac holds what this needs: the App Store Connect API key and the Play service account key in the keychain, and
// android/key.properties (the Play upload key) in each checkout.
const (
	appleTeamID       = "5P84RFGS9V"
	ascKeyID          = "PJH47K3YM3"
	ascIssuerID       = "2868fde7-eab6-40fa-b481-c60bf952c517"
	ascKeychainItem   = "appstoreconnect-api-key"
	playKeychainItem  = "google-play-api"
	releaseFile       = "release.json"
	pubspecFile       = "pubspec.yaml"
	xcodePath         = "/usr/bin:/bin:/usr/sbin:/sbin:/Applications/Xcode.app/Contents/Developer/usr/bin:/opt/homebrew/bin"
	storeNotesMax     = 500
	archivePath       = "build/ios/archive/Runner.xcarchive"
	bundlePath        = "build/app/outputs/bundle/release/app-release.aab"
	playAPI           = "https://androidpublisher.googleapis.com/androidpublisher/v3/applications/"
	playUploadAPI     = "https://androidpublisher.googleapis.com/upload/androidpublisher/v3/applications/"
	playTokenURL      = "https://oauth2.googleapis.com/token"
	playScope         = "https://www.googleapis.com/auth/androidpublisher"
	DefaultPlayTrack  = "production"
	testflightAlready = "Redundant Binary Upload"
)

// PlayTracks are the Google Play tracks ./publish can release a phone app to.
var PlayTracks = []string{"internal", "alpha", "beta", "production"}

var (
	pubspecVersionRe = regexp.MustCompile(`(?m)^version:\s*(\d+\.\d+\.\d+)\+(\d+)\s*$`)
	applicationIDRe  = regexp.MustCompile(`applicationId\s*=\s*"([^"]+)"`)
)

// StoreNotes are the "what's new" text of a phone app release, shown by Google Play (and kept in the tag).
type StoreNotes struct {
	PtBR string `json:"pt-BR"`
	EnUS string `json:"en-US"`
}

// ReleaseConfig is release.json: the production --dart-define values of a phone app, shared and per platform.
type ReleaseConfig struct {
	Common  map[string]string `json:"common"`
	IOS     map[string]string `json:"ios"`
	Android map[string]string `json:"android"`
}

// PubspecVersion is the version line of pubspec.yaml: the store version name and the build number.
type PubspecVersion struct {
	Name  string
	Build int
}

func readPubspec(dir string) (PubspecVersion, bool) {
	data, err := os.ReadFile(filepath.Join(dir, pubspecFile))
	if err != nil {
		return PubspecVersion{}, false
	}
	m := pubspecVersionRe.FindSubmatch(data)
	if m == nil {
		return PubspecVersion{}, false
	}
	build, _ := strconv.Atoi(string(m[2]))
	return PubspecVersion{Name: string(m[1]), Build: build}, true
}

// SetPubspecVersion writes "version: <name>+<build>" in pubspec.yaml, keeping the rest of the file.
func SetPubspecVersion(dir string, v PubspecVersion) error {
	path := filepath.Join(dir, pubspecFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !pubspecVersionRe.Match(data) {
		return fmt.Errorf("%s has no version: <name>+<build> line", pubspecFile)
	}
	line := fmt.Sprintf("version: %s+%d", v.Name, v.Build)
	out := pubspecVersionRe.ReplaceAll(data, []byte(line))
	return os.WriteFile(path, out, 0o644)
}

// NextBuild is the build number the next release of the phone app in dir takes (the stores need a higher one each time).
func NextBuild(dir string) int {
	v, _ := readPubspec(dir)
	return v.Build + 1
}

func readReleaseConfig(dir string) (ReleaseConfig, error) {
	var cfg ReleaseConfig
	data, err := os.ReadFile(filepath.Join(dir, releaseFile))
	if err != nil {
		return cfg, err
	}
	err = json.Unmarshal(data, &cfg)
	return cfg, err
}

// defineFile writes the merged common + platform defines to a private temporary file for --dart-define-from-file.
func defineFile(cfg ReleaseConfig, platform map[string]string) (string, error) {
	merged := map[string]string{}
	for k, v := range cfg.Common {
		merged[k] = v
	}
	for k, v := range platform {
		merged[k] = v
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	file, err := os.CreateTemp("", "ipalpha-defines-*.json")
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return "", err
	}
	_, err = file.Write(data)
	return file.Name(), err
}

func keychainHas(service string) bool {
	_, err := sys.Output("", "security", "find-generic-password", "-s", service)
	return err == nil
}

// keychainSecret reads a keychain item stored base64-encoded (raw JSON is accepted too). Never printed.
func keychainSecret(service string, account string) ([]byte, error) {
	args := []string{"find-generic-password", "-s", service, "-w"}
	if account != "" {
		args = append(args, "-a", account)
	}
	raw, err := sys.Output("", "security", args...)
	if err != nil {
		return nil, ui.NewProblem(i18n.T("publish_mobile_check_step"), i18n.T("publish_mobile_missing_key", service), i18n.T("publish_mobile_fix_keys"))
	}
	if strings.HasPrefix(raw, "{") {
		return []byte(raw), nil
	}
	return base64.StdEncoding.DecodeString(raw)
}

// MobileCheck stops a phone app release before anything is committed when this Mac cannot build or upload it.
func MobileCheck(dir string) error {
	step := i18n.T("publish_mobile_check_step")
	if runtime.GOOS != "darwin" || !sys.Has("xcodebuild") {
		return ui.NewProblem(step, i18n.T("publish_mobile_not_mac"))
	}
	if !sys.Has("flutter") {
		return ui.NewProblem(step, i18n.T("publish_mobile_no_flutter"), "https://docs.flutter.dev/get-started/install/macos")
	}
	if _, ok := readPubspec(dir); !ok {
		return ui.NewProblem(step, i18n.T("publish_mobile_no_version"))
	}
	if _, err := readReleaseConfig(dir); err != nil {
		return ui.NewProblem(step, i18n.T("publish_mobile_missing_release", filepath.Base(dir)), i18n.T("publish_mobile_fix_keys"))
	}
	if _, err := os.Stat(filepath.Join(dir, "android", "key.properties")); err != nil {
		return ui.NewProblem(step, i18n.T("publish_mobile_missing_upload_key"), i18n.T("publish_mobile_fix_keys"))
	}
	for _, item := range []string{ascKeychainItem, playKeychainItem} {
		if !keychainHas(item) {
			return ui.NewProblem(step, i18n.T("publish_mobile_missing_key", item), i18n.T("publish_mobile_fix_keys"))
		}
	}
	return nil
}

// run runs one build command in dir; extraEnv is added to the environment (later values win).
func run(step, dir string, extraEnv []string, name string, args ...string) error {
	var res sys.Result
	cmd := sys.Cmd{Dir: dir, Env: extraEnv, Name: name, Args: args, Log: ui.LogWriter()}
	_ = ui.Spinner(step, func() error { res = cmd.Run(); return nil })
	if res.Err != nil {
		return &ui.Problem{Step: step, Cause: strings.Join(ui.Tail(res.Output, 1), ""), Tail: ui.Tail(res.Output, 12)}
	}
	return nil
}

// ascKeyFile puts the App Store Connect API key in a private temporary file; the caller removes it.
func ascKeyFile() (string, error) {
	key, err := keychainSecret(ascKeychainItem, ascKeyID)
	if err != nil {
		return "", err
	}
	file, err := os.CreateTemp("", "AuthKey_*.p8")
	if err != nil {
		return "", err
	}
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return "", err
	}
	_, err = file.Write(key)
	return file.Name(), err
}

func ascArgs(keyPath string) []string {
	return []string{"-allowProvisioningUpdates", "-authenticationKeyPath", keyPath, "-authenticationKeyID", ascKeyID, "-authenticationKeyIssuerID", ascIssuerID}
}

// MobileBuild builds the iPhone archive and the Android bundle of the version now in pubspec.yaml.
func MobileBuild(dir string) error {
	v, _ := readPubspec(dir)
	label := fmt.Sprintf("%s (%d)", v.Name, v.Build)
	cfg, err := readReleaseConfig(dir)
	if err != nil {
		return err
	}
	if err := run(i18n.T("publish_mobile_build_step", label, "Flutter"), dir, nil, "flutter", "pub", "get"); err != nil {
		return err
	}

	iosDefines, err := defineFile(cfg, cfg.IOS)
	if err != nil {
		return err
	}
	defer os.Remove(iosDefines)
	iosStep := i18n.T("publish_mobile_build_step", label, "iPhone")
	if err := run(iosStep, dir, nil, "flutter", "build", "ios", "--release", "--config-only", "--dart-define-from-file="+iosDefines); err != nil {
		return err
	}
	keyPath, err := ascKeyFile()
	if err != nil {
		return err
	}
	defer os.Remove(keyPath)
	_ = os.RemoveAll(filepath.Join(dir, archivePath))
	archive := []string{"-workspace", "ios/Runner.xcworkspace", "-scheme", "Runner", "-configuration", "Release",
		"-destination", "generic/platform=iOS", "-archivePath", archivePath, "archive", "DEVELOPMENT_TEAM=" + appleTeamID}
	archive = append(archive, ascArgs(keyPath)...)
	xcodeEnv := []string{"PATH=" + xcodePath}
	if err := run(iosStep, dir, xcodeEnv, "xcodebuild", archive...); err != nil {
		return err
	}

	androidDefines, err := defineFile(cfg, cfg.Android)
	if err != nil {
		return err
	}
	defer os.Remove(androidDefines)
	androidStep := i18n.T("publish_mobile_build_step", label, "Android")
	return run(androidStep, dir, nil, "flutter", "build", "appbundle", "--release", "--dart-define-from-file="+androidDefines)
}

const exportOptions = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>method</key><string>app-store-connect</string>
  <key>destination</key><string>upload</string>
  <key>teamID</key><string>` + appleTeamID + `</string>
  <key>signingStyle</key><string>automatic</string>
  <key>uploadSymbols</key><true/>
  <key>manageAppVersionAndBuildNumber</key><false/>
</dict></plist>
`

// uploadTestFlight exports the archive straight to App Store Connect. A build App Store Connect already has counts as sent.
func uploadTestFlight(dir, label string) error {
	step := i18n.T("publish_mobile_testflight_step", label)
	keyPath, err := ascKeyFile()
	if err != nil {
		return err
	}
	defer os.Remove(keyPath)
	work, err := os.MkdirTemp("", "ipalpha-export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	plist := filepath.Join(work, "export.plist")
	if err := os.WriteFile(plist, []byte(exportOptions), 0o600); err != nil {
		return err
	}
	export := []string{"-exportArchive", "-archivePath", archivePath, "-exportOptionsPlist", plist, "-exportPath", filepath.Join(work, "out")}
	export = append(export, ascArgs(keyPath)...)
	var res sys.Result
	cmd := sys.Cmd{Dir: dir, Env: []string{"PATH=" + xcodePath}, Name: "xcodebuild", Args: export, Log: ui.LogWriter()}
	_ = ui.Spinner(step, func() error { res = cmd.Run(); return nil })
	if res.Err != nil && strings.Contains(res.Output, testflightAlready) {
		ui.Info(i18n.T("publish_mobile_already_testflight"))
		return nil
	}
	if res.Err != nil {
		return &ui.Problem{Step: step, Cause: strings.Join(ui.Tail(res.Output, 1), ""), Tail: ui.Tail(res.Output, 12)}
	}
	return nil
}

type playAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

type playJWTHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

type playJWTClaims struct {
	Iss   string `json:"iss"`
	Scope string `json:"scope"`
	Aud   string `json:"aud"`
	Iat   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
}

type playTokenAnswer struct {
	AccessToken string `json:"access_token"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

type playEdit struct {
	ID string `json:"id"`
}

type playBundle struct {
	VersionCode int `json:"versionCode"`
}

type playBundles struct {
	Bundles []playBundle `json:"bundles"`
}

type playNote struct {
	Language string `json:"language"`
	Text     string `json:"text"`
}

type playRelease struct {
	Name         string     `json:"name"`
	VersionCodes []string   `json:"versionCodes"`
	Status       string     `json:"status"`
	ReleaseNotes []playNote `json:"releaseNotes,omitempty"`
}

type playTrack struct {
	Track    string        `json:"track"`
	Releases []playRelease `json:"releases"`
}

type playClient struct {
	token string
	app   string
	http  *http.Client
}

func b64url(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

// newPlayClient signs in as the Play service account kept in the keychain.
func newPlayClient(app string) (playClient, error) {
	raw, err := keychainSecret(playKeychainItem, "")
	if err != nil {
		return playClient{}, err
	}
	var account playAccount
	if err := json.Unmarshal(raw, &account); err != nil {
		return playClient{}, err
	}
	block, _ := pem.Decode([]byte(account.PrivateKey))
	if block == nil {
		return playClient{}, errors.New("the Play service account key has no private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return playClient{}, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return playClient{}, errors.New("the Play service account key is not RSA")
	}
	now := time.Now().Unix()
	header, _ := json.Marshal(playJWTHeader{Alg: "RS256", Typ: "JWT"})
	claims, _ := json.Marshal(playJWTClaims{Iss: account.ClientEmail, Scope: playScope, Aud: playTokenURL, Iat: now, Exp: now + 3600})
	signed := b64url(header) + "." + b64url(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return playClient{}, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signed + "." + b64url(signature)}}
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.PostForm(playTokenURL, form)
	if err != nil {
		return playClient{}, err
	}
	defer resp.Body.Close()
	var answer playTokenAnswer
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return playClient{}, err
	}
	if answer.AccessToken == "" {
		return playClient{}, fmt.Errorf("%s %s", answer.Error, answer.Description)
	}
	return playClient{token: answer.AccessToken, app: app, http: client}, nil
}

// call sends one Play API request; out receives the JSON answer when not nil.
func (c playClient) call(method, endpoint string, body io.Reader, size int64, contentType string, out any) error {
	req, err := http.NewRequest(method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if size > 0 {
		req.ContentLength = size
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		text := strings.Join(strings.Fields(string(answer)), " ")
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, firstN(text, 400))
	}
	if out == nil || len(answer) == 0 {
		return nil
	}
	return json.Unmarshal(answer, out)
}

func (c playClient) callJSON(method, endpoint string, payload any, out any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.call(method, endpoint, bytes.NewReader(data), 0, "application/json", out)
}

func playApplicationID(dir string) (string, error) {
	for _, name := range []string{"build.gradle.kts", "build.gradle"} {
		data, err := os.ReadFile(filepath.Join(dir, "android", "app", name))
		if err != nil {
			continue
		}
		if m := applicationIDRe.FindSubmatch(data); m != nil {
			return string(m[1]), nil
		}
	}
	return "", errors.New("android/app/build.gradle(.kts) has no applicationId")
}

// uploadPlay puts the bundle of build v.Build on the track as a completed release with the notes. A bundle Play already
// has (an earlier upload, e.g. to internal testing) is reused instead of uploaded again.
func uploadPlay(dir string, v PubspecVersion, notes StoreNotes, track string) error {
	label := fmt.Sprintf("%s (%d)", v.Name, v.Build)
	step := i18n.T("publish_mobile_play_step", label, track)
	app, err := playApplicationID(dir)
	if err != nil {
		return ui.Wrap(step, err)
	}
	ship := func() error {
		client, err := newPlayClient(app)
		if err != nil {
			return err
		}
		var edit playEdit
		if err := client.callJSON("POST", playAPI+app+"/edits", struct{}{}, &edit); err != nil {
			return err
		}
		editURL := playAPI + app + "/edits/" + edit.ID
		var existing playBundles
		if err := client.call("GET", editURL+"/bundles", nil, 0, "", &existing); err != nil {
			return err
		}
		uploaded := false
		for _, b := range existing.Bundles {
			uploaded = uploaded || b.VersionCode == v.Build
		}
		if !uploaded {
			file, err := os.Open(filepath.Join(dir, bundlePath))
			if err != nil {
				return err
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil {
				return err
			}
			uploadURL := playUploadAPI + app + "/edits/" + edit.ID + "/bundles?uploadType=media"
			if err := client.call("POST", uploadURL, file, info.Size(), "application/octet-stream", nil); err != nil {
				return err
			}
		}
		release := playRelease{Name: label, VersionCodes: []string{strconv.Itoa(v.Build)}, Status: "completed"}
		for _, n := range []playNote{{Language: "pt-BR", Text: notes.PtBR}, {Language: "en-US", Text: notes.EnUS}} {
			if n.Text != "" {
				release.ReleaseNotes = append(release.ReleaseNotes, n)
			}
		}
		body := playTrack{Track: track, Releases: []playRelease{release}}
		if err := client.callJSON("PUT", editURL+"/tracks/"+track, body, nil); err != nil {
			return err
		}
		return client.call("POST", editURL+":commit", nil, 0, "", nil)
	}
	var shipErr error
	_ = ui.Spinner(step, func() error { shipErr = ship(); return nil })
	if shipErr != nil {
		return ui.NewProblem(step, i18n.T("publish_mobile_play_failed", shipErr.Error()))
	}
	return nil
}

// MobileShip sends the built release to TestFlight and to the Play track.
func MobileShip(dir string, notes StoreNotes, track string) error {
	v, _ := readPubspec(dir)
	label := fmt.Sprintf("%s (%d)", v.Name, v.Build)
	if err := uploadTestFlight(dir, label); err != nil {
		return err
	}
	if err := uploadPlay(dir, v, notes, track); err != nil {
		return err
	}
	ui.Done(i18n.T("publish_mobile_done", filepath.Base(dir), label, track))
	return nil
}

// MobileResume builds and ships the version already committed and tagged (an upload failed after the push).
// The notes come from the annotated tag.
func MobileResume(dir, track string) error {
	v, _ := readPubspec(dir)
	message, _ := sys.Git(dir, "tag", "-l", "--format=%(contents)", "v"+v.Name)
	var notes StoreNotes
	_ = json.Unmarshal([]byte(strings.TrimSpace(message)), &notes)
	if err := MobileBuild(dir); err != nil {
		return err
	}
	return MobileShip(dir, notes, track)
}

const storeNotesPrompt = `Write the store release notes ("what's new") of a new version of a church phone app, for the parents and volunteers who use it.
Plain everyday words, one or two short sentences saying what changes for them. No code, file, class or technical names, no version number. At most 400 characters each.
Reply with JSON only: {"pt-BR": "<Brazilian Portuguese>", "en-US": "<English>"}`

// MobileNotes asks the AI for the store notes from the same context as the version decision.
func MobileNotes(r catalog.Repo, dir string, cfg ai.Config) (StoreNotes, error) {
	ctx := context(dir, r)
	reply, err := ai.Ask(cfg, storeNotesPrompt+"\n\n"+ctx)
	if err != nil {
		return StoreNotes{}, err
	}
	start := strings.Index(reply, "{")
	end := strings.LastIndex(reply, "}")
	var notes StoreNotes
	if start < 0 || end < start || json.Unmarshal([]byte(reply[start:end+1]), &notes) != nil || notes.PtBR == "" || notes.EnUS == "" {
		return StoreNotes{}, &ai.Error{Engine: cfg.CLI, Detail: i18n.T("ai_empty_reply"), Hint: i18n.T("ai_hint_model")}
	}
	return StoreNotes{PtBR: CleanStoreNote(notes.PtBR), EnUS: CleanStoreNote(notes.EnUS)}, nil
}

// CleanStoreNote keeps one line of plain text within the Play limit.
func CleanStoreNote(text string) string {
	clean := strings.Trim(strings.Join(strings.Fields(text), " "), `"“”`)
	runes := []rune(clean)
	if len(runes) > storeNotesMax {
		clean = string(runes[:storeNotesMax])
	}
	return clean
}

// NotesTag is the annotated tag message of a phone app release: the store notes, so --resume ships the same text.
func NotesTag(notes StoreNotes) string {
	data, _ := json.Marshal(notes)
	return string(data)
}
