package webserver

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
)

// The global maintenance switch (gpu/maintenance.go): while it holds, no workspace or GPU kernel starts and no job is accepted (503 maintenance), the job queues hold what waits; running servers and jobs keep running.

// MaintenanceRequest switches the maintenance on: until when (Until, or Minutes from now; neither = until it is switched off) and a note for people.
type MaintenanceRequest struct {
	Until   *time.Time `json:"until" example:"2026-12-12T18:00:00+01:00"`
	Minutes int        `json:"minutes" example:"60"`
	Message string     `json:"message" example:"Update von JupyterHub."`
}

// MaintenanceResponse is the switch and whether it holds now, with the text refused people read.
type MaintenanceResponse struct {
	gpu.Maintenance
	On     bool   `json:"on"`
	Reason string `json:"reason,omitempty"`
}

func maintenanceResponse(c *gin.Context, m gpu.Maintenance) MaintenanceResponse {
	r := MaintenanceResponse{Maintenance: m, On: m.On(time.Now())}
	if r.On {
		r.Reason = m.Reason().In(msg.FromRequest(c.Request))
	}
	return r
}

// getMaintenance godoc
//
//	@ID				getMaintenance
//	@Summary		The maintenance switch
//	@Description	Whether a maintenance holds now (on), until when, and the text people get when a start or a job is refused for it. For everybody signed in, so clients can show it.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	MaintenanceResponse
//	@Router			/v1/maintenance [get]
func (s *Server) getMaintenance(c *gin.Context) {
	c.JSON(http.StatusOK, maintenanceResponse(c, s.gpu.Maintenance(c.Request.Context())))
}

// putMaintenance godoc
//
//	@ID				putMaintenance
//	@Summary		Switch the maintenance on
//	@Description	For admins: from now on no new workspace or GPU kernel starts and no new batch job is accepted (503 with code maintenance and the reason), and the job queues admit nothing more (Kueue stopPolicy Hold); running servers, kernels and jobs keep running. Ends at until (or minutes from now) or when switched off; without either it holds until switched off. Switching it on again replaces the end and the note.
//	@Tags			gpu
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		MaintenanceRequest	true	"end and note"
//	@Success		200		{object}	MaintenanceResponse
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/maintenance [put]
func (s *Server) putMaintenance(c *gin.Context) {
	var req MaintenanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, "invalid", msg.T("Ungültige Angaben (until als RFC 3339, minutes als Zahl, message als Text).", "Invalid input (until as RFC 3339, minutes as a number, message as text)."))
		return
	}
	now := time.Now()
	until := req.Until
	switch {
	case req.Minutes < 0 || (req.Minutes > 0 && until != nil):
		abort(c, http.StatusBadRequest, "invalid", msg.T("Entweder until oder minutes (positiv) angeben, nicht beides.", "Give either until or minutes (positive), not both."))
		return
	case req.Minutes > 0:
		t := now.Add(time.Duration(req.Minutes) * time.Minute)
		until = &t
	case until != nil && !until.After(now):
		abort(c, http.StatusBadRequest, "invalid", msg.T("until liegt nicht in der Zukunft.", "until is not in the future."))
		return
	}
	if until != nil {
		t := until.UTC().Truncate(time.Second)
		until = &t
	}
	if len(req.Message) > 500 {
		abort(c, http.StatusBadRequest, "invalid", msg.T("message ist länger als 500 Zeichen.", "message is longer than 500 characters."))
		return
	}
	m, err := s.gpu.SetMaintenance(c.Request.Context(), gpu.Maintenance{Active: true, Until: until, Message: req.Message, By: caller(c).Email})
	if err != nil && m.ID == 0 {
		s.fail(c, internalErrors, "maintenance", err)
		return
	}
	if err != nil {
		// Saved, but not every job queue holds yet: the fleet's reconcile sets them within a minute.
		s.log.Warnw("maintenance on, job queues not all held yet", "error", err)
	}
	s.log.Infow("maintenance switched on", "by", m.By, "until", m.Until, "message", m.Message)
	c.JSON(http.StatusOK, maintenanceResponse(c, m))
}

// deleteMaintenance godoc
//
//	@ID				deleteMaintenance
//	@Summary		Switch the maintenance off
//	@Description	For admins: starts and jobs are accepted again and the job queues admit what waits in them.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	MaintenanceResponse
//	@Failure		403	{object}	ErrorResponse
//	@Router			/v1/maintenance [delete]
func (s *Server) deleteMaintenance(c *gin.Context) {
	m, err := s.gpu.SetMaintenance(c.Request.Context(), gpu.Maintenance{})
	if err != nil && m.ID == 0 {
		s.fail(c, internalErrors, "maintenance", err)
		return
	}
	if err != nil {
		s.log.Warnw("maintenance off, job queues not all released yet", "error", err)
	}
	s.log.Infow("maintenance switched off", "by", caller(c).Email)
	c.JSON(http.StatusOK, maintenanceResponse(c, m))
}
