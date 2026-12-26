package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/viogus/oci-helper-go/internal/db"
)

func (s *Server) handleBatchCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		TenantIDs          []int64 `json:"tenant_ids"`
		InstancesPerTenant int     `json:"instances_per_tenant"`
		Region             string  `json:"region"`
		Shape              string  `json:"shape"`
		ImageID            string  `json:"image_id"`
		SubnetID           string  `json:"subnet_id"`
		AvailabilityDomain string  `json:"availability_domain"`
		BootVolumeSizeGB   int64   `json:"boot_volume_size_gb"`
		DisplayNamePrefix  string  `json:"display_name_prefix"`
		MultiTenant        bool    `json:"multi_tenant"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}
	if len(req.TenantIDs) == 0 {
		jsonErr(w, "at least one tenant required")
		return
	}
	if req.InstancesPerTenant < 1 {
		req.InstancesPerTenant = 1
	}
	if req.InstancesPerTenant > 50 {
		jsonErr(w, "instances_per_tenant must be <= 50")
		return
	}
	if req.BootVolumeSizeGB < 50 {
		req.BootVolumeSizeGB = 50
	}
	if req.DisplayNamePrefix == "" {
		req.DisplayNamePrefix = "oci-helper"
	}

	// When multi_tenant is true (or multiple tenant IDs provided), create a
	// parent task to track aggregate progress, then fan out one child task per
	// tenant. Each child runs independently through the existing batch_create
	// worker path. The existing single-tenant flow continues to work unchanged.
	isMulti := req.MultiTenant || len(req.TenantIDs) > 1

	var parentTaskID int64
	if isMulti {
		// Create parent tracking task.
		parentPayload, _ := json.Marshal(map[string]interface{}{
			"tenant_ids":           req.TenantIDs,
			"instances_per_tenant": req.InstancesPerTenant,
			"region":               req.Region,
			"shape":                req.Shape,
			"image_id":             req.ImageID,
			"display_name_prefix":  req.DisplayNamePrefix,
			"total_tenants":        len(req.TenantIDs),
		})
		parentTask := &db.Task{
			Type:     "batch_create_multi",
			Status:   "running",
			Progress: 0,
			Message:  fmt.Sprintf("0/%d tenants done", len(req.TenantIDs)),
			Payload:  string(parentPayload),
		}
		if err := s.store.CreateTask(parentTask); err != nil {
			s.apiErr(w, r, "create parent task: ", err)
			return
		}
		parentTaskID = parentTask.ID
		s.worker.Notify()
	}

	// Create one child task per tenant.
	var taskIDs []int64
	for _, tid := range req.TenantIDs {
		childPayload, _ := json.Marshal(map[string]interface{}{
			"tenant_id":            tid,
			"instances_per_tenant": req.InstancesPerTenant,
			"region":               req.Region,
			"shape":                req.Shape,
			"image_id":             req.ImageID,
			"subnet_id":            req.SubnetID,
			"availability_domain":  req.AvailabilityDomain,
			"boot_volume_size_gb":  req.BootVolumeSizeGB,
			"display_name_prefix":  req.DisplayNamePrefix,
			"parent_task_id":       parentTaskID,
		})
		task := &db.Task{
			TenantID:     tid,
			ParentTaskID: parentTaskID,
			Type:         "batch_create",
			Status:       "pending",
			Payload:      string(childPayload),
		}
		if err := s.store.CreateTask(task); err != nil {
			s.apiErr(w, r, "create task: ", err)
			return
		}
		taskIDs = append(taskIDs, task.ID)
	}
	s.audit(0, "batch-create:submit", strconv.Itoa(len(req.TenantIDs))+" tenants", r)
	jsonOK(w, map[string]interface{}{"task_ids": taskIDs, "status": "pending", "parent_task_id": parentTaskID})
}

func (s *Server) handleCreateTasks(w http.ResponseWriter, r *http.Request) {
	// G13: Parse sub-paths for /api/create-tasks/{id}/{action}
	subPath := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/api/create-tasks")
	subPath = strings.TrimPrefix(subPath, "/")
	if subPath != "" {
		parts := strings.SplitN(subPath, "/", 2)
		taskID, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || taskID <= 0 {
			jsonErr(w, "invalid task id")
			return
		}
		// POST /api/create-tasks/{id}/{action}
		if r.Method == http.MethodPost && len(parts) == 2 {
			action := parts[1]
			switch action {
			case "stop":
				if err := s.store.UpdateTaskStatus(taskID, "cancelled", 0, "stopped by user"); err != nil {
					s.apiErr(w, r, "update task: ", err)
					return
				}
				s.audit(0, "create-tasks:stop", strconv.FormatInt(taskID, 10), r)
				jsonOK(w, map[string]string{"status": "ok"})
			case "pause":
				if err := s.store.UpdateTaskStatus(taskID, "paused", 0, "paused by user"); err != nil {
					s.apiErr(w, r, "update task: ", err)
					return
				}
				s.audit(0, "create-tasks:pause", strconv.FormatInt(taskID, 10), r)
				jsonOK(w, map[string]string{"status": "ok"})
			case "resume":
				if err := s.store.UpdateTaskStatus(taskID, "pending", 0, "resumed by user"); err != nil {
					s.apiErr(w, r, "update task: ", err)
					return
				}
				s.worker.Notify()
				s.audit(0, "create-tasks:resume", strconv.FormatInt(taskID, 10), r)
				jsonOK(w, map[string]string{"status": "ok"})
			default:
				jsonErr(w, "unknown action: "+action+". Use stop|pause|resume")
			}
			return
		}
		// PUT /api/create-tasks/{id} — update task payload
		if r.Method == http.MethodPut && len(parts) == 1 {
			var body struct {
				Payload string `json:"payload"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				s.apiErr(w, r, "invalid body: ", err)
				return
			}
			if body.Payload == "" {
				jsonErr(w, "payload required for update")
				return
			}
			if err := s.store.UpdateTaskPayload(taskID, body.Payload); err != nil {
				s.apiErr(w, r, "update task: ", err)
				return
			}
			s.audit(0, "create-tasks:update", strconv.FormatInt(taskID, 10), r)
			jsonOK(w, map[string]string{"status": "ok"})
			return
		}
		jsonErr(w, "method not allowed for sub-path")
		return
	}

	switch r.Method {
	case http.MethodGet:
		keyword := r.URL.Query().Get("keyword")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		if size < 1 {
			size = 20
		}
		// List all tasks (no DB-level pagination) then filter in memory
		// so pagination total reflects actual batch_create count.
		all, err := s.store.ListAllTasks()
		if err != nil {
			s.apiErr(w, r, "list tasks: ", err)
			return
		}
		var filtered []db.Task
		for _, t := range all {
			if t.Type == "batch_create" || t.Type == "batch_create_multi" {
				if keyword != "" && !strings.Contains(strings.ToLower(t.Payload), strings.ToLower(keyword)) &&
					!strings.Contains(strings.ToLower(t.Status), strings.ToLower(keyword)) {
					continue
				}
				filtered = append(filtered, t)
			}
		}
		if filtered == nil {
			filtered = []db.Task{}
		}
		total := int64(len(filtered))
		// Apply pagination in memory
		start := (page - 1) * size
		if start > len(filtered) {
			start = len(filtered)
		}
		end := start + size
		if end > len(filtered) {
			end = len(filtered)
		}
		pageItems := filtered[start:end]
		jsonOK(w, map[string]interface{}{"data": pageItems, "total": total, "page": page, "size": size})

	case http.MethodPost:
		var req struct {
			Action  string  `json:"action"`
			TaskIDs []int64 `json:"task_ids"`
			TaskID  int64   `json:"task_id"`
			Payload string  `json:"payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			s.apiErr(w, r, "invalid body: ", err)
			return
		}
		switch req.Action {
		case "stop":
			if len(req.TaskIDs) == 0 {
				jsonErr(w, "task_ids required")
				return
			}
			for _, id := range req.TaskIDs {
				if err := s.store.UpdateTaskStatus(id, "cancelled", 0, "stopped by user"); err != nil {
					s.apiErr(w, r, "update task "+strconv.FormatInt(id, 10), err)
					return
				}
			}
			s.audit(0, "create-tasks:stop", strconv.FormatInt(req.TaskIDs[0], 10), r)
			jsonOK(w, map[string]string{"status": "ok"})
		case "pause":
			for _, id := range req.TaskIDs {
				if err := s.store.UpdateTaskStatus(id, "paused", 0, "paused by user"); err != nil {
					s.apiErr(w, r, "update task "+strconv.FormatInt(id, 10), err)
					return
				}
			}
			s.audit(0, "create-tasks:pause", strconv.Itoa(len(req.TaskIDs)), r)
			jsonOK(w, map[string]string{"status": "ok"})
		case "resume":
			for _, id := range req.TaskIDs {
				if err := s.store.UpdateTaskStatus(id, "pending", 0, "resumed by user"); err != nil {
					s.apiErr(w, r, "update task "+strconv.FormatInt(id, 10), err)
					return
				}
			}
			s.worker.Notify()
			s.audit(0, "create-tasks:resume", strconv.Itoa(len(req.TaskIDs)), r)
			jsonOK(w, map[string]string{"status": "ok"})
		case "delete":
			for _, id := range req.TaskIDs {
				if err := s.store.UpdateTaskStatus(id, "cancelled", 0, "deleted by user"); err != nil {
					s.apiErr(w, r, "update task "+strconv.FormatInt(id, 10), err)
					return
				}
			}
			s.audit(0, "create-tasks:delete", strconv.Itoa(len(req.TaskIDs)), r)
			jsonOK(w, map[string]string{"status": "ok"})
		case "update":
			if req.TaskID > 0 && req.Payload != "" {
				if err := s.store.UpdateTaskPayload(req.TaskID, req.Payload); err != nil {
					s.apiErr(w, r, "update task: ", err)
					return
				}
				s.audit(0, "create-tasks:update", strconv.FormatInt(req.TaskID, 10), r)
				jsonOK(w, map[string]string{"status": "ok"})
			} else {
				jsonErr(w, "task_id and payload required for update")
			}
		default:
			jsonErr(w, "unknown action: "+req.Action)
		}

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}
