package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/internal/txn"
	"github.com/the-maldridge/loto/rules"
)

// The configuration pages: machines, scopes, and work classes, the three
// objects a person shapes before any lock is ever taken. They sit behind
// LOTO:CONFIG at registration, the same grant the JSON config API gates
// on, so a browser and a terraform run are held to one rule.
//
// The writes here are the ones DESIGN.md warns about: a label change or a
// lowered limit can quietly re-posture locks that are already held. So
// every machine and scope write computes its impact before it commits and
// asks for confirmation when the proposal would create violations. A
// clean change commits without ceremony; a dangerous one makes the
// operator say so in writing.

// registerConfigRoutes mounts the configuration pages. The routes are
// flat under the top-level router rather than nested, because chi refuses
// to mount one path twice and a second Mount under the root sub-router is
// an easy way to spend an afternoon reading a panic.
func registerConfigRoutes(a *webapp.App, r webapp.Router) {
	r.Get("/config/machines", r.Guard(PermConfig, machinesList(a)))
	r.Get("/config/machines/new", r.Guard(PermConfig, machineForm(a, false)))
	r.Post("/config/machines/new", r.Guard(PermConfig, machineSubmit(a, false)))
	r.Get("/config/machines/{name}/edit", r.Guard(PermConfig, machineForm(a, true)))
	r.Post("/config/machines/{name}/edit", r.Guard(PermConfig, machineSubmit(a, true)))
	r.Post("/config/machines/{name}/delete", r.Guard(PermConfig, machineDelete(a)))

	r.Get("/config/scopes", r.Guard(PermConfig, scopesList(a)))
	r.Get("/config/scopes/new", r.Guard(PermConfig, scopeForm(a, false)))
	r.Post("/config/scopes/new", r.Guard(PermConfig, scopeSubmit(a, false)))
	r.Get("/config/scopes/{name}/edit", r.Guard(PermConfig, scopeForm(a, true)))
	r.Post("/config/scopes/{name}/edit", r.Guard(PermConfig, scopeSubmit(a, true)))
	r.Post("/config/scopes/{name}/delete", r.Guard(PermConfig, scopeDelete(a)))

	r.Get("/config/classes", r.Guard(PermConfig, classesList(a)))
	r.Get("/config/classes/new", r.Guard(PermConfig, classForm(a, false)))
	r.Post("/config/classes/new", r.Guard(PermConfig, classSubmit(a, false)))
	r.Get("/config/classes/{name}/edit", r.Guard(PermConfig, classForm(a, true)))
	r.Post("/config/classes/{name}/edit", r.Guard(PermConfig, classSubmit(a, true)))
	r.Post("/config/classes/{name}/delete", r.Guard(PermConfig, classDelete(a)))
}

//
// Machines
//

type machineRow struct {
	Name   string
	Labels string
}

func machinesList(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var machines []loto.Machine
		if err := a.DB.Raw().Order("name").Find(&machines).Error; err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		rows := make([]machineRow, 0, len(machines))
		for _, m := range machines {
			rows = append(rows, machineRow{Name: m.Name, Labels: formatLabels(m.Labels)})
		}
		a.View(w, r, "@loto/config_machines.p2", webapp.Context{"machines": rows})
	}
}

type machineDraft struct {
	Name   string
	Labels string
}

func machineForm(a *webapp.App, isEdit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := machineDraft{}
		if isEdit {
			var m loto.Machine
			if err := a.DB.Raw().Where("name = ?", pathParam(r, "name")).First(&m).Error; err != nil {
				a.Fail(w, r, http.StatusNotFound, fmt.Errorf("no such machine %q", pathParam(r, "name")))
				return
			}
			draft = machineDraft{Name: m.Name, Labels: formatLabels(m.Labels)}
		}
		renderMachineForm(a, w, r, draft, isEdit, nil, false, "")
	}
}

func renderMachineForm(a *webapp.App, w http.ResponseWriter, r *http.Request, draft machineDraft, isEdit bool, impact *api.ImpactReport, hasViolations bool, problem string) {
	action := "/config/machines/new"
	if isEdit {
		action = "/config/machines/" + draft.Name + "/edit"
	}
	a.View(w, r, "@loto/config_machine_form.p2", webapp.Context{
		"draft":         draft,
		"isEdit":        isEdit,
		"action":        action,
		"impact":        impact,
		"hasViolations": hasViolations,
		"problem":       problem,
	})
}

func machineSubmit(a *webapp.App, isEdit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := machineDraft{Name: r.FormValue("name"), Labels: r.FormValue("labels")}
		if isEdit {
			draft.Name = pathParam(r, "name")
		}
		draft.Name = strings.TrimSpace(draft.Name)
		if draft.Name == "" {
			renderMachineForm(a, w, r, draft, isEdit, nil, false, "")
			return
		}
		labels, err := parseLabels(draft.Labels)
		if err != nil {
			renderMachineForm(a, w, r, draft, isEdit, nil, false, err.Error())
			return
		}
		if !isEdit {
			taken, err := nameTaken(a, &loto.Machine{}, draft.Name)
			if err != nil {
				a.Fail(w, r, http.StatusInternalServerError, err)
				return
			}
			if taken {
				renderMachineForm(a, w, r, draft, isEdit, nil, false, errExists{"machine", draft.Name}.Error())
				return
			}
		}

		// The proposal is evaluated before anything is written, and the
		// report is surfaced for confirmation: a label change moves held
		// locks across scope boundaries, and DESIGN.md requires every
		// configuration write to compute its impact and ask before it
		// commits. The first submission never writes; it answers with the
		// impact and a confirmation.
		report, err := evaluateImpact(a.DB.Raw(), api.ImpactRequest{
			Machine: &api.MachineParams{Name: draft.Name, Labels: labels},
		})
		if err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		if r.FormValue("confirm") != "true" {
			renderMachineForm(a, w, r, draft, isEdit, &report, countViolations(report) > 0, "")
			return
		}

		if err := saveMachine(a, r.Context(), draft.Name, labels, !isEdit); err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		a.Flash(w, auth.FlashSuccess, "saved machine "+draft.Name)
		a.SeeOther(w, r, "/config/machines")
	}
}

func machineDelete(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := pathParam(r, "name")
		if err := deleteMachineRow(a, name); err != nil {
			a.Flash(w, auth.FlashError, err.Error())
			a.SeeOther(w, r, "/config/machines")
			return
		}
		a.Flash(w, auth.FlashSuccess, "deleted machine "+name)
		a.SeeOther(w, r, "/config/machines")
	}
}

// saveMachine creates or updates a machine and rebuilds every scope's
// membership for it in one transaction, the same invariant the JSON API
// keeps: the membership cache is never stale between transactions.
func saveMachine(a *webapp.App, ctx context.Context, name string, labels loto.Labels, create bool) error {
	return txn.Config(ctx, a.DB.Raw(), func(tx *gorm.DB) error {
		var m loto.Machine
		err := tx.Where("name = ?", name).First(&m).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			m = loto.Machine{Name: name, Labels: labels}
			if err := tx.Create(&m).Error; err != nil {
				return err
			}
		case err != nil:
			return err
		case create:
			return errExists{"machine", name}
		default:
			m.Labels = labels
			if err := tx.Save(&m).Error; err != nil {
				return err
			}
		}
		return rules.RebuildMachine(ctx, tx, &m)
	})
}

func deleteMachineRow(a *webapp.App, name string) error {
	return txn.Config(context.Background(), a.DB.Raw(), func(tx *gorm.DB) error {
		var m loto.Machine
		if err := tx.Where("name = ?", name).First(&m).Error; err != nil {
			return err
		}
		var held int64
		if err := tx.Model(&loto.Lock{}).
			Where("machine_id = ? AND (expires_at IS NULL OR expires_at > ?)", m.ID, time.Now().UTC()).
			Count(&held).Error; err != nil {
			return err
		}
		if held > 0 {
			return errHeld{what: "machine", count: held}
		}
		if err := tx.Where("machine_id = ?", m.ID).Delete(&loto.ScopeMember{}).Error; err != nil {
			return err
		}
		return tx.Delete(&m).Error
	})
}

//
// Scopes
//

type scopeRow struct {
	Name       string
	Selectors  string
	WriteLimit string
	ReadLimit  string
}

func scopesList(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var scopes []loto.Scope
		if err := a.DB.Raw().Order("name").Find(&scopes).Error; err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		rows := make([]scopeRow, 0, len(scopes))
		for _, s := range scopes {
			rows = append(rows, scopeRow{
				Name:       s.Name,
				Selectors:  selectorsText(s.Selectors),
				WriteLimit: limitText(s.WriteLimit),
				ReadLimit:  limitText(s.ReadLimit),
			})
		}
		a.View(w, r, "@loto/config_scopes.p2", webapp.Context{"scopes": rows})
	}
}

type scopeDraft struct {
	Name      string
	Selectors string

	// SelectorsLocked marks selectors the textarea cannot express.
	// They are shown as JSON and an edit leaves them alone.
	SelectorsLocked bool

	WriteLimit string
	ReadLimit  string
}

func scopeForm(a *webapp.App, isEdit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := scopeDraft{}
		if isEdit {
			var s loto.Scope
			if err := a.DB.Raw().Where("name = ?", pathParam(r, "name")).First(&s).Error; err != nil {
				a.Fail(w, r, http.StatusNotFound, fmt.Errorf("no such scope %q", pathParam(r, "name")))
				return
			}
			draft = scopeDraft{
				Name:       s.Name,
				Selectors:  selectorsText(s.Selectors),
				WriteLimit: limitText(s.WriteLimit),
				ReadLimit:  limitText(s.ReadLimit),

				SelectorsLocked: !formEditable(s.Selectors),
			}
		}
		renderScopeForm(a, w, r, draft, isEdit, nil, false, "")
	}
}

func renderScopeForm(a *webapp.App, w http.ResponseWriter, r *http.Request, draft scopeDraft, isEdit bool, impact *api.ImpactReport, hasViolations bool, problem string) {
	action := "/config/scopes/new"
	if isEdit {
		action = "/config/scopes/" + draft.Name + "/edit"
	}
	a.View(w, r, "@loto/config_scope_form.p2", webapp.Context{
		"draft":         draft,
		"isEdit":        isEdit,
		"action":        action,
		"impact":        impact,
		"hasViolations": hasViolations,
		"problem":       problem,
	})
}

func scopeSubmit(a *webapp.App, isEdit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := scopeDraft{
			Name:       r.FormValue("name"),
			Selectors:  r.FormValue("selectors"),
			WriteLimit: r.FormValue("writeLimit"),
			ReadLimit:  r.FormValue("readLimit"),
		}
		if isEdit {
			draft.Name = pathParam(r, "name")
		}
		draft.Name = strings.TrimSpace(draft.Name)
		if draft.Name == "" {
			renderScopeForm(a, w, r, draft, isEdit, nil, false, "")
			return
		}

		writeLimit, err := parseLimit(draft.WriteLimit)
		if err != nil {
			renderScopeForm(a, w, r, draft, isEdit, nil, false, "write limit: "+err.Error())
			return
		}
		readLimit, err := parseLimit(draft.ReadLimit)
		if err != nil {
			renderScopeForm(a, w, r, draft, isEdit, nil, false, "read limit: "+err.Error())
			return
		}

		// Class limits, external checks, and selectors the textarea
		// cannot express are not editable here; an edit preserves them
		// rather than dropping them, because a form that silently deletes
		// policy is worse than one that refuses to edit.
		var existing loto.Scope
		err = a.DB.Raw().Where("name = ?", draft.Name).First(&existing).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			if isEdit {
				a.Fail(w, r, http.StatusNotFound, fmt.Errorf("no such scope %q", draft.Name))
				return
			}
		case err != nil:
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		case !isEdit:
			renderScopeForm(a, w, r, draft, isEdit, nil, false, errExists{"scope", draft.Name}.Error())
			return
		}

		var selectors loto.SelectorList
		if isEdit && !formEditable(existing.Selectors) {
			selectors = existing.Selectors
			draft.Selectors = selectorsText(selectors)
			draft.SelectorsLocked = true
		} else if selectors, err = parseSelectors(draft.Selectors); err != nil {
			renderScopeForm(a, w, r, draft, isEdit, nil, false, err.Error())
			return
		}

		proposed := api.ScopeParams{
			Name:        draft.Name,
			Selectors:   selectors,
			WriteLimit:  writeLimit,
			ReadLimit:   readLimit,
			ClassLimits: existing.ClassLimits,
			Checkers:    existing.Checkers,
		}
		report, err := evaluateImpact(a.DB.Raw(), api.ImpactRequest{Scope: &proposed})
		if err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		if r.FormValue("confirm") != "true" {
			renderScopeForm(a, w, r, draft, isEdit, &report, countViolations(report) > 0, "")
			return
		}

		if err := saveScope(a, r.Context(), proposed, !isEdit); err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		a.Flash(w, auth.FlashSuccess, "saved scope "+draft.Name)
		a.SeeOther(w, r, "/config/scopes")
	}
}

func scopeDelete(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := pathParam(r, "name")
		if err := deleteScopeRow(a, name); err != nil {
			a.Flash(w, auth.FlashError, err.Error())
			a.SeeOther(w, r, "/config/scopes")
			return
		}
		a.Flash(w, auth.FlashSuccess, "deleted scope "+name)
		a.SeeOther(w, r, "/config/scopes")
	}
}

func saveScope(a *webapp.App, ctx context.Context, p api.ScopeParams, create bool) error {
	scope := loto.Scope{
		Name:        p.Name,
		Selectors:   p.Selectors,
		WriteLimit:  p.WriteLimit,
		ReadLimit:   p.ReadLimit,
		ClassLimits: p.ClassLimits,
		Checkers:    p.Checkers,
	}
	return txn.Config(ctx, a.DB.Raw(), func(tx *gorm.DB) error {
		var existing loto.Scope
		err := tx.Where("name = ?", scope.Name).First(&existing).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			if err := tx.Create(&scope).Error; err != nil {
				return err
			}
		case err != nil:
			return err
		case create:
			return errExists{"scope", scope.Name}
		default:
			scope.ID = existing.ID
			scope.CreatedAt = existing.CreatedAt
			if err := tx.Save(&scope).Error; err != nil {
				return err
			}
		}
		return rules.RebuildScope(ctx, tx, &scope)
	})
}

func deleteScopeRow(a *webapp.App, name string) error {
	return txn.Config(context.Background(), a.DB.Raw(), func(tx *gorm.DB) error {
		var s loto.Scope
		if err := tx.Where("name = ?", name).First(&s).Error; err != nil {
			return err
		}
		var held int64
		if err := tx.Model(&loto.Lock{}).
			Where("machine_id IN (?) AND (expires_at IS NULL OR expires_at > ?)",
				tx.Model(&loto.ScopeMember{}).Select("machine_id").Where("scope_id = ?", s.ID),
				time.Now().UTC()).
			Count(&held).Error; err != nil {
			return err
		}
		if held > 0 {
			return errHeld{what: "scope", count: held}
		}
		if err := tx.Where("scope_id = ?", s.ID).Delete(&loto.ScopeMember{}).Error; err != nil {
			return err
		}
		return tx.Delete(&s).Error
	})
}

//
// Work classes
//

type classRow struct {
	Name        string
	Description string
}

func classesList(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var classes []loto.WorkClass
		if err := a.DB.Raw().Order("name").Find(&classes).Error; err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		rows := make([]classRow, 0, len(classes))
		for _, c := range classes {
			rows = append(rows, classRow{Name: c.Name, Description: c.Description})
		}
		a.View(w, r, "@loto/config_classes.p2", webapp.Context{"classes": rows})
	}
}

type classDraft struct {
	Name        string
	Description string
}

func classForm(a *webapp.App, isEdit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := classDraft{}
		if isEdit {
			var c loto.WorkClass
			if err := a.DB.Raw().Where("name = ?", pathParam(r, "name")).First(&c).Error; err != nil {
				a.Fail(w, r, http.StatusNotFound, fmt.Errorf("no such work class %q", pathParam(r, "name")))
				return
			}
			draft = classDraft{Name: c.Name, Description: c.Description}
		}
		renderClassForm(a, w, r, draft, isEdit, "")
	}
}

func renderClassForm(a *webapp.App, w http.ResponseWriter, r *http.Request, draft classDraft, isEdit bool, problem string) {
	action := "/config/classes/new"
	if isEdit {
		action = "/config/classes/" + draft.Name + "/edit"
	}
	a.View(w, r, "@loto/config_class_form.p2", webapp.Context{
		"draft":   draft,
		"isEdit":  isEdit,
		"action":  action,
		"problem": problem,
	})
}

func classSubmit(a *webapp.App, isEdit bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := classDraft{Name: r.FormValue("name"), Description: r.FormValue("description")}
		if isEdit {
			draft.Name = pathParam(r, "name")
		}
		draft.Name = strings.TrimSpace(draft.Name)
		if draft.Name == "" {
			renderClassForm(a, w, r, draft, isEdit, "")
			return
		}
		if err := saveClass(a, draft.Name, draft.Description, !isEdit); err != nil {
			var exists errExists
			if errors.As(err, &exists) {
				renderClassForm(a, w, r, draft, isEdit, exists.Error())
				return
			}
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}
		a.Flash(w, auth.FlashSuccess, "saved work class "+draft.Name)
		a.SeeOther(w, r, "/config/classes")
	}
}

func classDelete(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := pathParam(r, "name")
		if err := deleteClassRow(a, name); err != nil {
			a.Flash(w, auth.FlashError, err.Error())
			a.SeeOther(w, r, "/config/classes")
			return
		}
		a.Flash(w, auth.FlashSuccess, "deleted work class "+name)
		a.SeeOther(w, r, "/config/classes")
	}
}

func saveClass(a *webapp.App, name, description string, create bool) error {
	return txn.Config(context.Background(), a.DB.Raw(), func(tx *gorm.DB) error {
		var existing loto.WorkClass
		err := tx.Where("name = ?", name).First(&existing).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			return tx.Create(&loto.WorkClass{Name: name, Description: description}).Error
		case err != nil:
			return err
		case create:
			return errExists{"work class", name}
		default:
			existing.Description = description
			return tx.Save(&existing).Error
		}
	})
}

func deleteClassRow(a *webapp.App, name string) error {
	return txn.Config(context.Background(), a.DB.Raw(), func(tx *gorm.DB) error {
		var c loto.WorkClass
		if err := tx.Where("name = ?", name).First(&c).Error; err != nil {
			return err
		}
		var held int64
		if err := tx.Model(&loto.Lock{}).
			Where("work_class = ? AND (expires_at IS NULL OR expires_at > ?)", name, time.Now().UTC()).
			Count(&held).Error; err != nil {
			return err
		}
		if held > 0 {
			return errHeld{what: "work class", count: held}
		}
		return tx.Delete(&c).Error
	})
}

// errExists reports a "new" form naming something already there.
type errExists struct {
	what, name string
}

func (e errExists) Error() string {
	return "a " + e.what + " named " + strconv.Quote(e.name) + " already exists; edit it instead"
}

// nameTaken reports whether a row of model's table has the name.
func nameTaken(a *webapp.App, model any, name string) (bool, error) {
	var n int64
	err := a.DB.Raw().Model(model).Where("name = ?", name).Count(&n).Error
	return n > 0, err
}

//
// Form field formatting and parsing
//

// formEditable reports whether the selectors survive a round trip
// through the textarea. Match expressions never do, nor do labels
// holding the form's own punctuation.
func formEditable(list loto.SelectorList) bool {
	parsed, err := parseSelectors(formatSelectors(list))
	return err == nil && slices.EqualFunc(list, parsed, func(a, b loto.Selector) bool {
		return len(a.MatchExpressions) == 0 && maps.Equal(a.MatchLabels, b.MatchLabels)
	})
}

// selectorsText renders selectors for display: in the form's own syntax
// when that is faithful, as JSON otherwise.
func selectorsText(list loto.SelectorList) string {
	if formEditable(list) {
		return formatSelectors(list)
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// countViolations totals the violation lines across every scope in a
// report. It is the number the confirmation gate keys on: a proposal that
// would create violations is not committed without a second, explicit
// submission.
func countViolations(report api.ImpactReport) int {
	n := 0
	for _, s := range report.Scopes {
		n += len(s.Violations)
	}
	return n
}

// formatLabels renders a label set as sorted "key=value" lines, the shape
// the form's textarea expects. Sorting keeps the field stable across
// edits so a no-op save does not show a diff that is only reordering.
func formatLabels(labels loto.Labels) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+"="+labels[k])
	}
	return strings.Join(lines, "\n")
}

// parseLabels reads "key=value" lines into a label set. A line without an
// equals sign is refused rather than guessed at: a label is an input to
// every selector in the system, and a typo'd one is how a machine drifts
// out of the scope that was protecting it.
func parseLabels(text string) (loto.Labels, error) {
	labels := loto.Labels{}
	for _, line := range splitLines(text) {
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("label %q is not key=value", line)
		}
		labels[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return labels, nil
}

// formatSelectors renders a selector list as one selector per line. Each
// line is a comma-separated list of "key=value" pairs, the matchLabels of
// a single selector. A selector that constrains nothing — the one that
// matches every machine — is rendered as a bare asterisk, because an
// empty line would be dropped and the selector would vanish.
//
// Match expressions are not representable in this form; formEditable
// detects such lists, and they are edited through the API, not here.
func formatSelectors(list loto.SelectorList) string {
	lines := make([]string, 0, len(list))
	for _, s := range list {
		if len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 {
			lines = append(lines, "*")
			continue
		}
		keys := make([]string, 0, len(s.MatchLabels))
		for k := range s.MatchLabels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, k+"="+s.MatchLabels[k])
		}
		lines = append(lines, strings.Join(pairs, ","))
	}
	return strings.Join(lines, "\n")
}

// parseSelectors reads selector lines into a selector list. Each line is
// one selector; a comma separates its label equalities. "*" is the empty
// selector that matches every machine. An empty textarea yields an empty
// list, which matches nothing — the misconfiguration the engine refuses
// locks over, surfaced here at the point the operator can still fix it.
func parseSelectors(text string) (loto.SelectorList, error) {
	var list loto.SelectorList
	for _, line := range splitLines(text) {
		if line == "*" {
			list = append(list, loto.Selector{})
			continue
		}
		ml := map[string]string{}
		for _, pair := range strings.Split(line, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			k, v, ok := strings.Cut(pair, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("selector %q is not key=value pairs", line)
			}
			ml[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		list = append(list, loto.Selector{MatchLabels: ml})
	}
	return list, nil
}

// limitText renders a limit for a table cell or a form field: "12",
// "25%", or an empty string for no limit.
func limitText(l *loto.LimitValue) string {
	if l == nil {
		return ""
	}
	return limitString(*l)
}

// parseLimit reads "12", "25%", or an empty string into a limit. An empty
// string is no limit, which is a real answer, not a missing one: a scope
// without a write limit simply does not cap writes.
func parseLimit(text string) (*loto.LimitValue, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	percent := strings.HasSuffix(text, "%")
	if percent {
		text = strings.TrimSuffix(text, "%")
	}
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return nil, fmt.Errorf("%q is not a whole number", text)
	}
	l := loto.LimitValue{Percent: percent, Value: n}
	if !l.Valid() {
		return nil, fmt.Errorf("%q is out of range", text)
	}
	return &l, nil
}
