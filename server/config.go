package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/the-maldridge/webapp"
	"gorm.io/gorm"

	"github.com/the-maldridge/loto"
	"github.com/the-maldridge/loto/api"
	"github.com/the-maldridge/loto/internal/txn"
	"github.com/the-maldridge/loto/rules"
)

// putMachine creates or updates a machine. A label change rebuilds
// every scope's membership for that machine inside the same
// transaction, so the cache is never stale between transactions.
func putMachine(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var params api.MachineParams
		if err := decodeJSON(r, &params); err != nil {
			writeError(w, http.StatusBadRequest, "malformed request: "+err.Error())
			return
		}
		if params.Name == "" {
			writeError(w, http.StatusBadRequest, "a name is mandatory")
			return
		}

		err := txn.Config(r.Context(), a.DB.Raw(), func(tx *gorm.DB) error {
			var m loto.Machine
			err := tx.Where("name = ?", params.Name).First(&m).Error
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				m = loto.Machine{Name: params.Name, Labels: params.Labels}
				if err := tx.Create(&m).Error; err != nil {
					return err
				}
			case err != nil:
				return err
			default:
				m.Labels = params.Labels
				if err := tx.Save(&m).Error; err != nil {
					return err
				}
			}
			return rules.RebuildMachine(r.Context(), tx, &m)
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, params)
	}
}

// deleteMachine removes a machine. A machine that holds locks is not
// deletable: the locks would outlive the thing they name.
func deleteMachine(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := pathParam(r, "name")
		err := txn.Config(r.Context(), a.DB.Raw(), func(tx *gorm.DB) error {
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
				return errHeld{"machine", held}
			}
			if err := tx.Where("machine_id = ?", m.ID).Delete(&loto.ScopeMember{}).Error; err != nil {
				return err
			}
			return tx.Delete(&m).Error
		})
		writeTxError(w, err)
	}
}

// putScope creates or updates a scope and rebuilds its membership.
func putScope(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var params api.ScopeParams
		if err := decodeJSON(r, &params); err != nil {
			writeError(w, http.StatusBadRequest, "malformed request: "+err.Error())
			return
		}
		if params.Name == "" {
			writeError(w, http.StatusBadRequest, "a name is mandatory")
			return
		}
		scope := loto.Scope{
			Name:        params.Name,
			Selectors:   params.Selectors,
			WriteLimit:  params.WriteLimit,
			ReadLimit:   params.ReadLimit,
			ClassLimits: params.ClassLimits,
			Checkers:    params.Checkers,
		}

		err := txn.Config(r.Context(), a.DB.Raw(), func(tx *gorm.DB) error {
			var existing loto.Scope
			err := tx.Where("name = ?", scope.Name).First(&existing).Error
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				if err := tx.Create(&scope).Error; err != nil {
					return err
				}
			case err != nil:
				return err
			default:
				scope.ID = existing.ID
				scope.CreatedAt = existing.CreatedAt
				if err := tx.Save(&scope).Error; err != nil {
					return err
				}
			}
			return rules.RebuildScope(r.Context(), tx, &scope)
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, scope)
	}
}

// deleteScope removes a scope. A scope whose members hold locks is
// not deletable: deleting the policy out from under held work is the
// dangerous direction.
func deleteScope(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := pathParam(r, "name")
		err := txn.Config(r.Context(), a.DB.Raw(), func(tx *gorm.DB) error {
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
				return errHeld{"scope", held}
			}
			if err := tx.Where("scope_id = ?", s.ID).Delete(&loto.ScopeMember{}).Error; err != nil {
				return err
			}
			return tx.Delete(&s).Error
		})
		writeTxError(w, err)
	}
}

// putClass creates or updates a work class.
func putClass(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var params api.ClassParams
		if err := decodeJSON(r, &params); err != nil {
			writeError(w, http.StatusBadRequest, "malformed request: "+err.Error())
			return
		}
		if params.Name == "" {
			writeError(w, http.StatusBadRequest, "a name is mandatory")
			return
		}

		err := txn.Config(r.Context(), a.DB.Raw(), func(tx *gorm.DB) error {
			var existing loto.WorkClass
			err := tx.Where("name = ?", params.Name).First(&existing).Error
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				return tx.Create(&loto.WorkClass{Name: params.Name, Description: params.Description}).Error
			case err != nil:
				return err
			default:
				existing.Description = params.Description
				return tx.Save(&existing).Error
			}
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, params)
	}
}

// deleteClass removes a work class that no held lock references.
func deleteClass(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := pathParam(r, "name")
		err := txn.Config(r.Context(), a.DB.Raw(), func(tx *gorm.DB) error {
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
				return errHeld{"work class", held}
			}
			return tx.Delete(&c).Error
		})
		writeTxError(w, err)
	}
}

// errHeld reports a delete refused because held work references the
// thing. It is a distinct type so writeTxError can answer 409.
type errHeld struct {
	what  string
	count int64
}

func (e errHeld) Error() string {
	return "refusing: " + e.what + " still holds " + strconv.FormatInt(e.count, 10) + " locks"
}

// writeTxError maps a config transaction's failure onto the wire.
func writeTxError(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, gorm.ErrRecordNotFound):
		writeError(w, http.StatusNotFound, "no such record")
	default:
		var held errHeld
		if errors.As(err, &held) {
			writeError(w, http.StatusConflict, held.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
