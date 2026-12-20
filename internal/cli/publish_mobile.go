package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ipalpha-dev/tooling/internal/i18n"
	"github.com/ipalpha-dev/tooling/internal/publish"
	"github.com/ipalpha-dev/tooling/internal/sys"
	"github.com/ipalpha-dev/tooling/internal/ui"
)

// mobilePlan: this Mac must be able to build and upload (checked before anything is committed) and the release needs
// store notes, written by the AI and shown in the plan, or typed by hand.
func mobilePlan(p *publish.Plan, o publish.Options) error {
	p.Track = o.Track
	if err := publish.MobileCheck(p.Dir); err != nil {
		if !o.DryRun {
			return err
		}
		ui.Warning(err.Error())
	}
	if o.AI.Enabled() {
		var notes publish.StoreNotes
		var askErr error
		label := i18n.T("publish_printer_writing_notes", o.AI.Label())
		_ = ui.Spinner(label, func() error { notes, askErr = publish.MobileNotes(p.Repo, p.Dir, o.AI); return nil })
		if askErr == nil {
			p.Store = notes
			return nil
		}
		ui.Warning(i18n.T("publish_ai_failed", o.AI.Label()) + ": " + firstLine(askErr.Error()))
	}
	if !ui.Interactive() {
		return ui.NewProblem(i18n.T("publish_decide_step", p.Repo.Name), i18n.T("publish_ai_unavailable_ci"), "./publish --engine <cli>", "ipalpha ai")
	}
	required := func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New(i18n.T("publish_message_required"))
		}
		return nil
	}
	pt, err := ui.Input(i18n.T("publish_mobile_notes_pt"), i18n.T("publish_mobile_notes_desc"), "", required)
	if err != nil {
		return err
	}
	en, err := ui.Input(i18n.T("publish_mobile_notes_en"), i18n.T("publish_mobile_notes_desc"), "", required)
	if err != nil {
		return err
	}
	p.Store = publish.StoreNotes{PtBR: publish.CleanStoreNote(pt), EnUS: publish.CleanStoreNote(en)}
	return nil
}

func printMobilePlan(p publish.Plan) {
	build := publish.NextBuild(p.Dir)
	label := fmt.Sprintf("%s (%d)", p.Next, build)
	ui.Printf("  %s %s\n", ui.Bold.Render(i18n.T("publish_mobile_notes_pt")+":"), p.Store.PtBR)
	ui.Printf("  %s %s\n", ui.Bold.Render(i18n.T("publish_mobile_notes_en")+":"), p.Store.EnUS)
	ui.Printf("  %s\n", ui.Bold.Render(i18n.T("publish_printer_steps")+":"))
	ui.Printf("    · %s\n", i18n.T("publish_mobile_plan_build", label))
	ui.Printf("    · %s\n", i18n.T("publish_mobile_plan_git", label, p.Next))
	ui.Printf("    · %s\n", i18n.T("publish_mobile_plan_testflight", label))
	ui.Printf("    · %s\n", i18n.T("publish_mobile_plan_play", label, p.Track))
}

// resumeMobile builds and ships the phone app version already committed and tagged (an upload failed after the push).
func resumeMobile(dir, folder string, dry bool, track string) error {
	if st, _ := sys.Git(dir, "status", "--porcelain"); st != "" {
		return ui.NewProblem(i18n.T("cmd_publish"), i18n.T("publish_must_be_clean", folder))
	}
	if err := publish.MobileCheck(dir); err != nil {
		return err
	}
	v := publish.CurrentVersion(dir)
	ui.Info(i18n.T("publish_mobile_resume_plan", folder, v, track))
	if dry {
		return nil
	}
	return publish.MobileResume(dir, track)
}
