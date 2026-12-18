package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/the-maldridge/webapp"
	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/core"
)

// writeJSON answers with a JSON body and the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeError answers with the error envelope.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, api.ErrorEnvelope{Error: msg})
}

// decodeJSON reads a request body into dst, rejecting anything that is
// not well-formed JSON.
func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// lockDTOs converts engine locks to wire form, naming the machines.
func lockDTOs(d *gorm.DB, locks []loto.Lock) []api.Lock {
	out := make([]api.Lock, 0, len(locks))
	if len(locks) == 0 {
		return out
	}
	ids := make([]uint, 0, len(locks))
	for _, l := range locks {
		ids = append(ids, l.MachineID)
	}
	var machines []loto.Machine
	d.Where("id IN ?", ids).Find(&machines)
	names := make(map[uint]string, len(machines))
	for _, m := range machines {
		names[m.ID] = m.Name
	}
	for _, l := range locks {
		out = append(out, api.Lock{
			ID:         l.ID,
			Machine:    names[l.MachineID],
			Holder:     l.Holder,
			HolderKind: l.HolderKind,
			Mode:       l.Mode,
			WorkClass:  l.WorkClass,
			Reason:     l.Reason,
			AcquiredAt: l.AcquiredAt,
			UpdatedAt:  l.UpdatedAt,
			ExpiresAt:  l.ExpiresAt,
		})
	}
	return out
}

// writeEngineError maps an engine failure onto the wire: refusals are
// a 422 carrying the full aggregated report; anything else is a 400.
func writeEngineError(w http.ResponseWriter, err error) {
	var refusals core.Refusals
	if errors.As(err, &refusals) {
		out := make([]api.Refusal, 0, len(refusals))
		for _, x := range refusals {
			out = append(out, api.Refusal{Machine: x.Machine, Scope: x.Scope, Reason: x.Reason, Permanent: x.Permanent})
		}
		writeJSON(w, http.StatusUnprocessableEntity, api.AcquireResponse{Refusals: out})
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// acquire locks every named machine or none. A refusal is a 422 whose
// body carries every check that failed, not just the first.
func acquire(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var params api.AcquireParams
		if err := decodeJSON(r, &params); err != nil {
			writeError(w, http.StatusBadRequest, "malformed request: "+err.Error())
			return
		}
		if params.Force && !hasPerm(a, r, PermForce) {
			writeError(w, http.StatusForbidden, "LOTO:FORCE is required to force a lock")
			return
		}

		identity, kind, err := holderOf(a, r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}

		self, _ := certHost(a, r)
		result, err := e.Acquire(r.Context(), core.AcquireRequest{
			Machines:   params.Machines,
			Mode:       params.Mode,
			WorkClass:  params.WorkClass,
			Reason:     params.Reason,
			Holder:     identity,
			HolderKind: kind,
			TTL:        time.Duration(params.TTLSeconds) * time.Second,
			Force:      params.Force,

			OnlyMachine: self,
		})
		if err != nil {
			writeEngineError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, api.AcquireResponse{
			Locks:     lockDTOs(a.DB.Raw(), result.Locks),
			Cancelled: lockDTOs(a.DB.Raw(), result.Cancelled),
		})
	}
}

// listLocks reports the held locks, optionally filtered to one machine
// or one scope's membership.
func listLocks(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := a.DB.Raw().Model(&loto.Lock{}).
			Where("expires_at IS NULL OR expires_at > ?", time.Now().UTC())

		if machine := r.URL.Query().Get("machine"); machine != "" {
			var m loto.Machine
			if err := a.DB.Raw().Where("name = ?", machine).First(&m).Error; err != nil {
				writeError(w, http.StatusNotFound, "no such machine "+machine)
				return
			}
			q = q.Where("machine_id = ?", m.ID)
		}
		if scope := r.URL.Query().Get("scope"); scope != "" {
			var s loto.Scope
			if err := a.DB.Raw().Where("name = ?", scope).First(&s).Error; err != nil {
				writeError(w, http.StatusNotFound, "no such scope "+scope)
				return
			}
			q = q.Where("machine_id IN (?)",
				a.DB.Raw().Model(&loto.ScopeMember{}).Select("machine_id").Where("scope_id = ?", s.ID))
		}

		var locks []loto.Lock
		if err := q.Order("id").Find(&locks).Error; err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"locks": lockDTOs(a.DB.Raw(), locks)})
	}
}

// renew extends a held lock. There is no grace window: the engine
// re-checks holder and liveness, and the limits are untouched by a
// renew because nothing new was acquired.
func renew(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := webapp.ParamUint(r, "id")
		if err != nil {
			writeError(w, http.StatusBadRequest, "malformed lock id")
			return
		}
		var params api.RenewParams
		if err := decodeJSON(r, &params); err != nil {
			writeError(w, http.StatusBadRequest, "malformed request: "+err.Error())
			return
		}
		if params.TTLSeconds <= 0 {
			writeError(w, http.StatusBadRequest, "ttl_seconds must be positive")
			return
		}
		identity, _, err := holderOf(a, r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}

		lock, err := e.Renew(r.Context(), uint(id), identity, time.Duration(params.TTLSeconds)*time.Second)
		if err != nil {
			writeEngineError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, lockDTOs(a.DB.Raw(), []loto.Lock{*lock})[0])
	}
}

// release removes a lock. Releasing someone else's lock requires
// LOTO:RELEASE-ANY; the engine also enforces that the actor is the
// holder unless the widening is asked for.
func release(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := webapp.ParamUint(r, "id")
		if err != nil {
			writeError(w, http.StatusBadRequest, "malformed lock id")
			return
		}
		any, err := strconv.ParseBool(r.URL.Query().Get("any"))
		if err != nil {
			any = false
		}
		if _, isHost := certHost(a, r); any && isHost {
			writeError(w, http.StatusForbidden, "a host certificate releases only its own locks")
			return
		}
		if any && !hasPerm(a, r, PermReleaseAny) {
			writeError(w, http.StatusForbidden, "LOTO:RELEASE-ANY is required to release another holder's lock")
			return
		}
		identity, _, err := holderOf(a, r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, err.Error())
			return
		}

		if err := e.Release(r.Context(), uint(id), identity, any); err != nil {
			writeEngineError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// events reports the audit trail, newest first.
func events(a *webapp.App, e *core.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit <= 0 {
			limit = 100
		}
		if limit > 1000 {
			limit = 1000
		}

		query := a.DB.Raw().Model(&loto.LockEvent{})
		if machine := q.Get("machine"); machine != "" {
			var m loto.Machine
			if err := a.DB.Raw().Where("name = ?", machine).First(&m).Error; err != nil {
				writeError(w, http.StatusNotFound, "no such machine "+machine)
				return
			}
			query = query.Where("machine_id = ?", m.ID)
		}
		if lockID := q.Get("lock_id"); lockID != "" {
			id, err := strconv.ParseUint(lockID, 10, 64)
			if err != nil {
				writeError(w, http.StatusBadRequest, "malformed lock_id")
				return
			}
			query = query.Where("lock_id = ?", id)
		}
		if action := q.Get("action"); action != "" {
			query = query.Where("action = ?", action)
		}

		var rows []loto.LockEvent
		if err := query.Order("at DESC, id DESC").Limit(limit).Find(&rows).Error; err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		out := make([]api.Event, 0, len(rows))
		names := machineNames(a.DB.Raw())
		for _, row := range rows {
			out = append(out, api.Event{
				ID:      row.ID,
				LockID:  row.LockID,
				Machine: names[row.MachineID],
				Action:  row.Action,
				Actor:   row.Actor,
				At:      row.At,
				Detail:  row.Detail,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": out})
	}
}

// machineNames loads the name map used to denormalize events.
func machineNames(d *gorm.DB) map[uint]string {
	var machines []loto.Machine
	d.Find(&machines)
	names := make(map[uint]string, len(machines))
	for _, m := range machines {
		names[m.ID] = m.Name
	}
	return names
}

// pathParam reads a chi URL parameter.
func pathParam(r *http.Request, name string) string {
	return chi.URLParam(r, name)
}
