package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/console"
	"pims/internal/pipeline"
)

// consoleTimeout bounds one console call, so a stalled database cannot hold a request.
const consoleTimeout = 15 * time.Second

// registerConsole adds the console's routes. The MRN in a path is read by the
// console, which normalises it.
func (s *Service) registerConsole(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/console/fake/patient", s.handleFakePatient)
	mux.HandleFunc("POST /api/console/patients", s.handleCreatePatient)
	mux.HandleFunc("GET /api/console/patients/{mrn}", s.handleFindPatient)
	mux.HandleFunc("PUT /api/console/patients/{mrn}", s.handleUpdatePatient)
	mux.HandleFunc("GET /api/console/patients/{mrn}/appointments", s.handleAppointments)
	mux.HandleFunc("GET /api/console/patients/{mrn}/fake-appointment", s.handleFakeAppointment)
	mux.HandleFunc("POST /api/console/patients/{mrn}/appointments", s.handleCreateAppointment)
	mux.HandleFunc("PUT /api/console/appointments/{id}", s.handleUpdateAppointment)
}

// consoleDo is the shape of every console call: it gets the backend, runs fn
// within a deadline and answers with what fn returns, or with why it failed.
// what names the action for the activity log.
func consoleDo[T any](s *Service, w http.ResponseWriter, r *http.Request, status int, what string, fn func(ctx context.Context, c console.Service) (T, error)) {
	c, err := s.pipe.Console()
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), consoleTimeout)
		defer cancel()
		var v T
		if v, err = fn(ctx, c); err == nil {
			writeJSON(w, status, v)
			return
		}
	}
	s.writeConsoleError(w, r, what, err)
}

// MySQL errors a retry can get past: a lock wait that timed out, and a deadlock.
const (
	mysqlLockWaitTimeout = 1205
	mysqlDeadlock        = 1213
)

// mysqlErrors names the driver errors the activity log is likely to show, so a
// line says what went wrong without the driver's message, which can quote the
// value that was refused.
var mysqlErrors = map[uint16]string{
	1062:                 "duplicate entry",
	1264:                 "value out of range",
	1366:                 "incorrect value",
	1406:                 "value too long",
	1452:                 "foreign key",
	mysqlLockWaitTimeout: "lock wait timeout",
	mysqlDeadlock:        "deadlock",
}

// logAttrs describes a failure for the activity log. A database error is reduced to
// its number and a fixed name: its message can repeat part of what the operator
// typed, and the log goes to every browser.
func logAttrs(what string, err error) []any {
	attrs := []any{"action", what}
	var me *mysql.MySQLError
	if !errors.As(err, &me) {
		return append(attrs, "error", err)
	}
	// The console wraps the driver's error with the step that failed: "insert patient: Error 1366...".
	if step := strings.TrimSuffix(strings.TrimSuffix(err.Error(), me.Error()), ": "); step != "" {
		attrs = append(attrs, "step", step)
	}
	name, ok := mysqlErrors[me.Number]
	if !ok {
		name = "database error"
	}
	return append(attrs, slog.Group("mysql", "number", me.Number, "name", name))
}

// busy reports a failure a retry can get past.
func busy(err error) bool {
	var me *mysql.MySQLError
	return errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &me) && (me.Number == mysqlLockWaitTimeout || me.Number == mysqlDeadlock))
}

// writeConsoleError answers a failed console call. The messages of the
// console's own errors are for the person using it. A database error can name
// tables and keys, so the client only learns that it failed, and the activity
// log gets what is safe to say about it.
func (s *Service) writeConsoleError(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, console.ErrInvalid):
		writeError(w, http.StatusBadRequest, err)
	case errors.Is(err, console.ErrNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, console.ErrConflict), errors.Is(err, pipeline.ErrNotReady):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, pipeline.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, err)
	case busy(err):
		if r.Context().Err() == nil {
			s.log.Warn("Console request timed out or was blocked", logAttrs(what, err)...)
		}
		writeError(w, http.StatusServiceUnavailable, errors.New("the database is busy; try again"))
	default:
		// A person who closed the tab is not a failure.
		if r.Context().Err() == nil {
			s.log.Error("Console request failed", logAttrs(what, err)...)
		}
		writeError(w, http.StatusInternalServerError, errors.New("the request could not be completed; the activity log has the details"))
	}
}

// decodeStrict reads a request body that is one JSON object of the fields the
// console knows. The writes replace a whole record, so a misspelled field must not
// be skipped over as if it were left out, and nothing may follow the object.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, e := dec.Token(); e != io.EOF {
			err = errors.New("trailing data")
		}
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	var wrongType *json.UnmarshalTypeError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("the request is too large"))
	case errors.As(err, &wrongType):
		writeError(w, http.StatusBadRequest, fmt.Errorf("%s has the wrong type: it must be a %s", wrongType.Field, jsonKind(wrongType.Type.Kind().String())))
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		writeError(w, http.StatusBadRequest, fmt.Errorf("unknown field %s", strings.TrimPrefix(err.Error(), "json: unknown field ")))
	case err.Error() == "trailing data":
		writeError(w, http.StatusBadRequest, errors.New("the request has more than one JSON value in it"))
	default:
		writeError(w, http.StatusBadRequest, errors.New("the request is not valid JSON"))
	}
	return false
}

// jsonKind names a Go kind as a JSON type.
func jsonKind(kind string) string {
	if strings.HasPrefix(kind, "int") || strings.HasPrefix(kind, "uint") || strings.HasPrefix(kind, "float") {
		return "number"
	}
	return kind
}

func (s *Service) handleFakePatient(w http.ResponseWriter, r *http.Request) {
	consoleDo(s, w, r, http.StatusOK, "make up a patient", func(_ context.Context, c console.Service) (console.PatientInput, error) {
		return c.FakePatient(), nil
	})
}

func (s *Service) handleCreatePatient(w http.ResponseWriter, r *http.Request) {
	var in console.PatientInput
	if !decodeStrict(w, r, &in) {
		return
	}
	consoleDo(s, w, r, http.StatusCreated, "register a patient", func(ctx context.Context, c console.Service) (console.Patient, error) {
		p, err := c.CreatePatient(ctx, in)
		if err == nil {
			s.log.Info("Registered a patient", "mrn", p.MRN, "id", p.ID)
		}
		return p, err
	})
}

func (s *Service) handleFindPatient(w http.ResponseWriter, r *http.Request) {
	consoleDo(s, w, r, http.StatusOK, "find a patient", func(ctx context.Context, c console.Service) (console.Patient, error) {
		return c.FindPatient(ctx, r.PathValue("mrn"))
	})
}

func (s *Service) handleUpdatePatient(w http.ResponseWriter, r *http.Request) {
	var in console.PatientInput
	if !decodeStrict(w, r, &in) {
		return
	}
	consoleDo(s, w, r, http.StatusOK, "update a patient", func(ctx context.Context, c console.Service) (console.Patient, error) {
		p, err := c.UpdatePatient(ctx, r.PathValue("mrn"), in)
		if err == nil {
			s.log.Info("Updated a patient", "mrn", p.MRN, "id", p.ID)
		}
		return p, err
	})
}

func (s *Service) handleAppointments(w http.ResponseWriter, r *http.Request) {
	consoleDo(s, w, r, http.StatusOK, "list appointments", func(ctx context.Context, c console.Service) ([]console.Appointment, error) {
		return c.Appointments(ctx, r.PathValue("mrn"))
	})
}

func (s *Service) handleFakeAppointment(w http.ResponseWriter, r *http.Request) {
	consoleDo(s, w, r, http.StatusOK, "make up an appointment", func(ctx context.Context, c console.Service) (console.AppointmentInput, error) {
		return c.FakeAppointment(ctx, r.PathValue("mrn"))
	})
}

func (s *Service) handleCreateAppointment(w http.ResponseWriter, r *http.Request) {
	var in console.AppointmentInput
	if !decodeStrict(w, r, &in) {
		return
	}
	consoleDo(s, w, r, http.StatusCreated, "book an appointment", func(ctx context.Context, c console.Service) (console.Appointment, error) {
		a, err := c.CreateAppointment(ctx, r.PathValue("mrn"), in)
		if err == nil {
			s.log.Info("Booked an appointment", "id", a.ID, "patient_id", a.PatientID)
		}
		return a, err
	})
}

func (s *Service) handleUpdateAppointment(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, errors.New("the appointment id is not a number"))
		return
	}
	var in console.AppointmentInput
	if !decodeStrict(w, r, &in) {
		return
	}
	consoleDo(s, w, r, http.StatusOK, "update an appointment", func(ctx context.Context, c console.Service) (console.Appointment, error) {
		a, err := c.UpdateAppointment(ctx, id, in)
		if err == nil {
			s.log.Info("Updated an appointment", "id", a.ID, "patient_id", a.PatientID, "status", a.Status)
		}
		return a, err
	})
}
