package handler

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"

	"kronize/internal/auth"
	"kronize/internal/db"
	"kronize/internal/model"
	"kronize/internal/scheduler"

	"github.com/go-chi/chi/v5"
)

type accessError struct {
	Code int
	Err  error
}

func (e *accessError) Error() string { return e.Err.Error() }

func canAccessJob(database *sql.DB, userID int64, role string, jobID int64, forWrite bool) (*model.Job, *accessError) {
	job, err := db.GetJobByID(database, jobID)
	if err != nil {
		return nil, &accessError{Code: http.StatusNotFound, Err: fmt.Errorf("job not found")}
	}
	ok, err := db.UserCanAccessJob(database, jobID, userID, role)
	if err != nil {
		return nil, &accessError{Code: http.StatusInternalServerError, Err: fmt.Errorf("access check failed")}
	}
	if !ok {
		if forWrite {
			return nil, &accessError{Code: http.StatusForbidden, Err: fmt.Errorf("forbidden")}
		}
		return nil, &accessError{Code: http.StatusNotFound, Err: fmt.Errorf("job not found")}
	}
	return job, nil
}

func accessErrorJSON(w http.ResponseWriter, err *accessError) {
	http.Error(w, fmt.Sprintf(`{"error":"%s"}`, err.Err.Error()), err.Code)
}

func ListJobs(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		enabledOnly := r.URL.Query().Get("enabled") == "true"
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		jobs, err := db.ListJobs(database, enabledOnly, userID, role)
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to list jobs")
			return
		}
		if jobs == nil {
			jobs = []*model.Job{}
		}
		for _, j := range jobs {
			if j.EnvVars != "" && j.EnvVars != "{}" {
				j.EnvVars = `{"masked":true}`
			}
			j.PythonCode = ""
		}
		jsonResponse(w, http.StatusOK, jobs)
	}
}

func CreateJob(database *sql.DB, sched *scheduler.Scheduler, scriptsDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		var req model.CreateJobRequest
		if err := decodeJSON(r, &req); err != nil {
			jsonError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if req.Name == "" || req.CronExpression == "" || req.PythonCode == "" || req.ImageID == 0 {
			jsonError(w, http.StatusBadRequest, "name, cron_expression, and python_code required")
			return
		}
		runnerImg, err := db.GetRunnerImageByID(database, req.ImageID)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid image_id")
			return
		}
		if err := model.ValidateRunnerImageRef(runnerImg.Image); err != nil {
			slog.Warn("rejected job creation with forbidden runner image", "user_id", userID, "role", role, "image_id", req.ImageID, "image", runnerImg.Image, "error", err)
			jsonError(w, http.StatusBadRequest, "runner image is not permitted")
			return
		}
		mappings, err := model.ParseAndValidateHostMappings(req.HostMappings)
		if err != nil {
			slog.Warn("rejected job creation with invalid host_mappings", "user_id", userID, "role", role, "error", err)
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		envVars, err := model.ParseAndValidateEnvVars(req.EnvVars)
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		if role != "admin" && (len(mappings) > 0 || len(envVars) > 0) {
			slog.Warn("forbidden non-admin job creation with host_mappings or env_vars", "user_id", userID, "role", role, "mappings_count", len(mappings), "env_count", len(envVars))
			jsonError(w, http.StatusForbidden, "only admins can configure host_mappings or env_vars")
			return
		}
		job, err := db.CreateJob(database, req, userID)
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to create job")
			return
		}
		slog.Info("job created", "job_id", job.ID, "name", job.Name, "user_id", userID, "role", role, "image_id", job.ImageID, "host_mappings_count", len(mappings), "env_vars_count", len(envVars))
		sched.AddJob(job)
		resp := *job
		resp.EnvVars = ""
		jsonResponse(w, http.StatusCreated, &resp)
	}
}

func GetJob(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid job id")
			return
		}
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		job, aerr := canAccessJob(database, userID, role, id, false)
		if aerr != nil {
			accessErrorJSON(w, aerr)
			return
		}
		vis, err := db.GetVisibility(database, id)
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to load visibility")
			return
		}
		job.Visibility = vis
		jsonResponse(w, http.StatusOK, job)
	}
}

func UpdateJobVisibility(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid job id")
			return
		}
		userID := auth.UserIDFromContext(r.Context())
		job, err := db.GetJobByID(database, id)
		if err != nil {
			jsonError(w, http.StatusNotFound, "job not found")
			return
		}
		if job.CreatedBy != userID {
			jsonError(w, http.StatusForbidden, "only the job owner can manage visibility")
			return
		}
		var targets []model.VisibilityTarget
		if err := decodeJSON(r, &targets); err != nil {
			jsonError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		for _, t := range targets {
			switch t.Type {
			case "user":
				if t.UserID <= 0 {
					jsonError(w, http.StatusBadRequest, "invalid user target")
					return
				}
				if _, err := db.GetUserByID(database, t.UserID); err != nil {
					jsonError(w, http.StatusBadRequest, "unknown user")
					return
				}
			case "role":
				if t.Role != "admin" {
					jsonError(w, http.StatusBadRequest, "unsupported role target")
					return
				}
			default:
				jsonError(w, http.StatusBadRequest, "invalid target type")
				return
			}
		}
		if err := db.ReplaceVisibility(database, id, targets); err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to update visibility")
			return
		}
		vis, err := db.GetVisibility(database, id)
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to load visibility")
			return
		}
		jsonResponse(w, http.StatusOK, vis)
	}
}

func UpdateJob(database *sql.DB, sched *scheduler.Scheduler, scriptsDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid job id")
			return
		}
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		_, aerr := canAccessJob(database, userID, role, id, true)
		if aerr != nil {
			accessErrorJSON(w, aerr)
			return
		}
		var req model.UpdateJobRequest
		if err := decodeJSON(r, &req); err != nil {
			jsonError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if req.HostMappings != nil {
			mappings, err := model.ParseAndValidateHostMappings(*req.HostMappings)
			if err != nil {
				slog.Warn("rejected job update with invalid host_mappings", "job_id", id, "user_id", userID, "role", role, "error", err)
				jsonError(w, http.StatusBadRequest, err.Error())
				return
			}
			if role != "admin" && len(mappings) > 0 {
				slog.Warn("forbidden non-admin job update with host_mappings", "job_id", id, "user_id", userID, "role", role, "mappings_count", len(mappings))
				jsonError(w, http.StatusForbidden, "only admins can configure host_mappings")
				return
			}
		}
		if req.EnvVars != nil {
			envVars, err := model.ParseAndValidateEnvVars(*req.EnvVars)
			if err != nil {
				jsonError(w, http.StatusBadRequest, err.Error())
				return
			}
			if role != "admin" && len(envVars) > 0 {
				slog.Warn("forbidden non-admin job update with env_vars", "job_id", id, "user_id", userID, "role", role, "env_count", len(envVars))
				jsonError(w, http.StatusForbidden, "only admins can configure env_vars")
				return
			}
		}
		if req.ImageID != nil {
			runnerImg, err := db.GetRunnerImageByID(database, *req.ImageID)
			if err != nil {
				jsonError(w, http.StatusBadRequest, "invalid image_id")
				return
			}
			if err := model.ValidateRunnerImageRef(runnerImg.Image); err != nil {
				slog.Warn("rejected job update with forbidden runner image", "job_id", id, "user_id", userID, "role", role, "image_id", *req.ImageID, "image", runnerImg.Image, "error", err)
				jsonError(w, http.StatusBadRequest, "runner image is not permitted")
				return
			}
		}
		job, err := db.UpdateJob(database, id, req)
		if err != nil {
			jsonError(w, http.StatusNotFound, "job not found")
			return
		}
		slog.Info("job updated", "job_id", job.ID, "user_id", userID, "role", role)
		sched.UpdateJob(job)
		resp := *job
		resp.PythonCode = ""
		resp.EnvVars = ""
		jsonResponse(w, http.StatusOK, &resp)
	}
}

func DeleteJob(database *sql.DB, sched *scheduler.Scheduler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid job id")
			return
		}
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		_, aerr := canAccessJob(database, userID, role, id, true)
		if aerr != nil {
			accessErrorJSON(w, aerr)
			return
		}
		if err := db.DeleteJob(database, id); err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to delete job")
			return
		}
		sched.RemoveJob(id)
		jsonResponse(w, http.StatusOK, map[string]string{"message": "deleted"})
	}
}

func RunJob(database *sql.DB, sched *scheduler.Scheduler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid job id")
			return
		}
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		job, aerr := canAccessJob(database, userID, role, id, true)
		if aerr != nil {
			accessErrorJSON(w, aerr)
			return
		}
		execID, err := sched.TriggerNow(job)
		if err != nil {
			jsonError(w, http.StatusServiceUnavailable, "failed to trigger job")
			return
		}
		slog.Info("job triggered", "job_id", job.ID, "execution_id", execID, "user_id", userID, "role", role)
		jsonResponse(w, http.StatusAccepted, map[string]int64{"execution_id": execID})
	}
}

func ToggleJob(database *sql.DB, sched *scheduler.Scheduler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid job id")
			return
		}
		userID := auth.UserIDFromContext(r.Context())
		role := auth.RoleFromContext(r.Context())
		_, aerr := canAccessJob(database, userID, role, id, true)
		if aerr != nil {
			accessErrorJSON(w, aerr)
			return
		}
		current, err := db.GetJobByID(database, id)
		if err != nil {
			jsonError(w, http.StatusNotFound, "job not found")
			return
		}
		newEnabled := !current.Enabled
		upd := model.UpdateJobRequest{Enabled: &newEnabled}
		job, err := db.UpdateJob(database, id, upd)
		if err != nil {
			jsonError(w, http.StatusInternalServerError, "failed to toggle job")
			return
		}
		if newEnabled {
			sched.AddJob(job)
		} else {
			sched.RemoveJob(id)
		}
		resp := *job
		resp.PythonCode = ""
		resp.EnvVars = ""
		jsonResponse(w, http.StatusOK, &resp)
	}
}
