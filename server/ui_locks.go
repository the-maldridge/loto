package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/core"
)

// The lock board, the acquire form, and the audit log. These are the
// pages a person uses during an incident: see what is locked, lock
// what needs locking, and read back what happened. Every write here runs
// through the same engine the API runs through, so the rules a browser
// enforces and the rules a machine enforces are one set of rules.

// registerLockRoutes mounts the lock-operation routes on the top-level
// router. The board is open to any signed-in visitor — seeing what is
// locked is operational awareness, not a privileged act — while each write
// names the grant it needs at registration, the same grants the JSON API
// gates on.
func registerLockRoutes(a *webapp.App, r webapp.Router, e *core.Engine) {
	r.Get("/locks", r.RequireLogin(dashboard(a, e)))

	r.Get("/acquire", r.Guard(PermLock, acquireForm(a, e)))
	r.Post("/acquire", r.Guard(PermLock, acquireSubmit(a, e)))
	r.Post("/locks/{id}/release", r.Guard(PermLock, uiRelease(a, e)))

	r.Get("/events", r.Guard(PermAudit, eventsPage(a)))
}

// lockRow is one held lock as the board reads it. The booleans are
// resolved here rather than in the template: whether a person may release
// a given lock depends on their grants and on whose lock it is, and a
// template that decided that would hide a button the handler would then
// have to refuse, or show one it cannot honor.
type lockRow struct {
	ID         uint
	Machine    string
	Holder     string
	HolderKind string
	Mode       string
	WorkClass  string
	Reason     string
	AcquiredAt string
	ExpiresAt  string
	CanRelease bool
	ReleaseAny bool
}

// dashboard lists the locks that are held right now. Held-ness is derived
// from the clock, so the query is "the row exists and has not expired";
// an expired lock stops counting the instant its TTL passes, whether or
// not the reaper has run, and the board agrees with the engine about that
// for free.
func dashboard(a *webapp.App, _ *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var locks []loto.Lock
		if err := a.DB.Raw().Model(&loto.Lock{}).
			Where("expires_at IS NULL OR expires_at > ?", time.Now().UTC()).
			Order("id").Find(&locks).Error; err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}

		names := machineNames(a.DB.Raw())
		identity, _ := auth.MustIdentity(r)
		canLock := hasPerm(a, r, PermLock)
		canReleaseAny := hasPerm(a, r, PermReleaseAny)

		rows := make([]lockRow, 0, len(locks))
		for _, l := range locks {
			mine := l.Holder == identity
			rows = append(rows, lockRow{
				ID:         l.ID,
				Machine:    names[l.MachineID],
				Holder:     l.Holder,
				HolderKind: string(l.HolderKind),
				Mode:       string(l.Mode),
				WorkClass:  l.WorkClass,
				Reason:     l.Reason,
				AcquiredAt: uiTime(l.AcquiredAt),
				ExpiresAt:  expiryText(l.ExpiresAt, time.Now().UTC()),
				CanRelease: canLock && (mine || canReleaseAny),
				ReleaseAny: !mine,
			})
		}
		a.View(w, r, "@loto/dashboard.p2", webapp.Context{"locks": rows})
	}
}

// expiryText renders a lock's expiry, or says plainly that a human lock
// lives until released. A lock with no expiry is not a missing value; it
// is the absence of one, and the column should read that way.
func expiryText(exp *time.Time, now time.Time) string {
	if exp == nil {
		return "until released"
	}
	if !exp.After(now) {
		return "expired"
	}
	return uiTime(*exp)
}

// acquireDraft carries the acquire form's fields back to the page when a
// submission is refused, so the operator corrects the thing that was wrong
// instead of typing the whole request again mid-incident.
type acquireDraft struct {
	Machines  string
	Mode      string
	WorkClass string
	Reason    string
	Force     bool
}

// refusalRow is one line of an acquisition's refusal report.
type refusalRow struct {
	Machine string
	Scope   string
	Reason  string
}

// acquireForm renders the acquire page, empty on a plain GET.
func acquireForm(a *webapp.App, _ *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		renderAcquire(a, w, r, acquireDraft{}, nil)
	}
}

// renderAcquire draws the acquire page with a draft (for re-population
// after a refusal) and an optional refusal report. The work-class
// registry and the viewer's grants are resolved here so the template only
// has to lay them out.
func renderAcquire(a *webapp.App, w http.ResponseWriter, r *http.Request, draft acquireDraft, refusals []refusalRow) {
	var classes []loto.WorkClass
	a.DB.Raw().Order("name").Find(&classes)
	classNames := make([]string, 0, len(classes))
	for _, c := range classes {
		classNames = append(classNames, c.Name)
	}
	a.View(w, r, "@loto/acquire.p2", webapp.Context{
		"draft":       draft,
		"refusals":    refusals,
		"workClasses": classNames,
		"canForce":    hasPerm(a, r, PermForce),
	})
}

// acquireSubmit locks the named machines or none. A refusal is not an
// error page: it is the form again, carrying every check that failed,
// because an operator mid-incident learns everything wrong in one round
// trip rather than one violation at a time.
func acquireSubmit(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		draft := acquireDraft{
			Machines:  r.FormValue("machines"),
			Mode:      r.FormValue("mode"),
			WorkClass: r.FormValue("workClass"),
			Reason:    r.FormValue("reason"),
			Force:     r.FormValue("force") == "on",
		}
		machines := splitLines(draft.Machines)
		mode := loto.Mode(draft.Mode)

		// Validate before touching the engine so a malformed form is
		// answered with the form again, not an engine error.
		if len(machines) == 0 {
			renderAcquire(a, w, r, draft, []refusalRow{{Reason: "name at least one machine"}})
			return
		}
		if !mode.Valid() {
			renderAcquire(a, w, r, draft, []refusalRow{{Reason: "choose a mode"}})
			return
		}
		if draft.Reason == "" {
			renderAcquire(a, w, r, draft, []refusalRow{{Reason: "a reason is required"}})
			return
		}
		if draft.Force && !hasPerm(a, r, PermForce) {
			renderAcquire(a, w, r, draft, []refusalRow{{Reason: "LOTO:FORCE is required to force a lock"}})
			return
		}

		identity, kind, err := holderOf(a, r)
		if err != nil {
			a.Fail(w, r, http.StatusUnauthorized, err)
			return
		}

		self, _ := certHost(a, r)
		result, err := e.Acquire(r.Context(), core.AcquireRequest{
			Machines:   machines,
			Mode:       mode,
			WorkClass:  draft.WorkClass,
			Reason:     draft.Reason,
			Holder:     identity,
			HolderKind: kind,
			Force:      draft.Force,

			OnlyMachine: self,
		})
		if err != nil {
			var refusals core.Refusals
			if errors.As(err, &refusals) {
				rows := make([]refusalRow, 0, len(refusals))
				for _, x := range refusals {
					rows = append(rows, refusalRow{Machine: x.Machine, Scope: x.Scope, Reason: x.Reason})
				}
				renderAcquire(a, w, r, draft, rows)
				return
			}
			a.Flash(w, auth.FlashError, err.Error())
			a.SeeOther(w, r, "/acquire")
			return
		}

		msg := "locked " + pluralize(len(result.Locks), "machine")
		if len(result.Cancelled) > 0 {
			msg += ", cancelled " + pluralize(len(result.Cancelled), "conflicting lock")
		}
		a.Flash(w, auth.FlashSuccess, msg)
		a.SeeOther(w, r, "/locks")
	}
}

// uiRelease removes a lock. Releasing one's own lock needs only the lock
// grant; releasing another holder's needs LOTO:RELEASE-ANY, which is
// checked here rather than left to the template, so a hidden button is a
// courtesy and the refusal is the rule.
func uiRelease(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id64, err := webapp.ParamUint(r, "id")
		if err != nil {
			a.Fail(w, r, http.StatusBadRequest, err)
			return
		}
		identity, _, err := holderOf(a, r)
		if err != nil {
			a.Fail(w, r, http.StatusUnauthorized, err)
			return
		}

		var lock loto.Lock
		if err := a.DB.Raw().First(&lock, uint64(id64)).Error; err != nil {
			a.Flash(w, auth.FlashWarning, "that lock is no longer held")
			a.SeeOther(w, r, "/locks")
			return
		}

		any := lock.Holder != identity
		if _, isHost := certHost(a, r); any && isHost {
			a.Flash(w, auth.FlashError, "a host certificate releases only its own locks")
			a.SeeOther(w, r, "/locks")
			return
		}
		if any && !hasPerm(a, r, PermReleaseAny) {
			a.Flash(w, auth.FlashError, "LOTO:RELEASE-ANY is required to release another holder's lock")
			a.SeeOther(w, r, "/locks")
			return
		}

		if err := e.Release(r.Context(), uint(id64), identity, any); err != nil {
			a.Flash(w, auth.FlashError, err.Error())
			a.SeeOther(w, r, "/locks")
			return
		}
		a.Flash(w, auth.FlashSuccess, "released the lock on "+machineNameOf(a.DB.Raw(), lock.MachineID))
		a.SeeOther(w, r, "/locks")
	}
}

// eventsPage is the audit log, newest first. The trail is append-only and
// self-contained, so the page is a read of lock_events with the machine
// names folded back in; nothing here can change what it shows.
func eventsPage(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit <= 0 {
			limit = 200
		}
		if limit > 1000 {
			limit = 1000
		}

		query := a.DB.Raw().Model(&loto.LockEvent{})
		if machine := q.Get("machine"); machine != "" {
			var m loto.Machine
			if err := a.DB.Raw().Where("name = ?", machine).First(&m).Error; err != nil {
				a.View(w, r, "@loto/events.p2", webapp.Context{
					"events":  []eventRow{},
					"machine": machine,
					"filter":  "no such machine " + machine,
				})
				return
			}
			query = query.Where("machine_id = ?", m.ID)
		}
		if action := q.Get("action"); action != "" {
			query = query.Where("action = ?", action)
		}

		var rows []loto.LockEvent
		if err := query.Order("at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
			a.Fail(w, r, http.StatusInternalServerError, err)
			return
		}

		names := machineNames(a.DB.Raw())
		out := make([]eventRow, 0, len(rows))
		for _, row := range rows {
			lockID := ""
			if row.LockID != nil {
				lockID = strconv.FormatUint(uint64(*row.LockID), 10)
			}
			out = append(out, eventRow{
				ID:      row.ID,
				LockID:  lockID,
				Machine: names[row.MachineID],
				Action:  row.Action,
				Actor:   row.Actor,
				At:      uiTime(row.At),
				Detail:  row.Detail,
			})
		}
		a.View(w, r, "@loto/events.p2", webapp.Context{
			"events":  out,
			"machine": q.Get("machine"),
		})
	}
}

// eventRow is one audit-log line as the page reads it.
type eventRow struct {
	ID      uint
	LockID  string
	Machine string
	Action  string
	Actor   string
	At      string
	Detail  string
}

// machineNameOf resolves a machine id to its name for a flash message,
// falling back to the id when the machine is gone.
func machineNameOf(d *gorm.DB, id uint) string {
	var m loto.Machine
	if err := d.Where("id = ?", id).First(&m).Error; err != nil {
		return "machine " + strconv.FormatUint(uint64(id), 10)
	}
	return m.Name
}

// pluralize counts a noun for a flash message: "1 machine", "2 machines".
func pluralize(n int, noun string) string {
	return strconv.Itoa(n) + " " + noun
}
