package api

// The api layer is a pure HTTP adapter (migration M7/M8): every
// domain use case lives in an internal/app service assembled by
// compose and injected as Services. The former Deps service
// locator (20 concrete fields + 12 hooks) is gone; a nil service
// falls back to an empty instance whose availability checks
// return the same structured 503s partial assemblies always got.

import (
	"net/http"

	appapprovals "lever/internal/app/approvals"
	appauth "lever/internal/app/auth"
	appbrowser "lever/internal/app/browser"
	"lever/internal/app/canvas"
	"lever/internal/app/capabilities"
	appchat "lever/internal/app/chat"
	"lever/internal/app/customnodes"
	appenv "lever/internal/app/env"
	"lever/internal/app/knowledge"
	appobservability "lever/internal/app/observability"
	apppolicy "lever/internal/app/policy"
	"lever/internal/app/recipes"
	appsettings "lever/internal/app/settings"
	appsystem "lever/internal/app/system"
	apptasks "lever/internal/app/tasks"
	appworkflows "lever/internal/app/workflows"
)

// Services is the application-service set compose assembles and
// injects (migration M8).
type Services struct {
	Recipes       *recipes.Service
	Canvas        *canvas.Service
	CustomNodes   *customnodes.Service
	Capabilities  *capabilities.Service
	Knowledge     *knowledge.Service
	Browser       *appbrowser.Service
	System        *appsystem.Service
	Policy        *apppolicy.Service
	Auth          *appauth.Service
	Env           *appenv.Service
	Tasks         *apptasks.Service
	Workflows     *appworkflows.Service
	Approvals     *appapprovals.Service
	Observability *appobservability.Service
	Chat          *appchat.Service
	Settings      *appsettings.Service
}

// WithServices attaches the compose-assembled application
// services; returns the server. Two callbacks point back into
// the api layer and are wired here when compose left them nil:
// canvas Push (agent-ui redraw) and the capabilities pre-change
// snapshot (backup hook).
func (s *Server) WithServices(svc *Services) *Server {
	s.services = svc
	if svc != nil {
		if svc.Canvas != nil && svc.Canvas.Push == nil {
			svc.Canvas.Push = s.pushCanvasToUI
		}
		if svc.Capabilities != nil && svc.Capabilities.Snapshot == nil {
			svc.Capabilities.Snapshot = s.snapshotBeforeChange
		}
	}
	return s
}

// CronJob / CronManager aliases (the types live in the
// application layer now; kept for handler/compose callers).
type CronJob = appsystem.CronJob
type CronManager = appsystem.CronManager

// systemSvc / policySvc return the compose-assembled services,
// or empty fallbacks whose Has* checks report unavailable.
func (s *Server) systemSvc() *appsystem.Service {
	if s.services != nil && s.services.System != nil {
		return s.services.System
	}
	return &appsystem.Service{}
}

func (s *Server) policySvc() *apppolicy.Service {
	if s.services != nil && s.services.Policy != nil {
		return s.services.Policy
	}
	return &apppolicy.Service{DataDir: s.dataDir}
}

func (s *Server) authSvc() *appauth.Service {
	if s.services != nil && s.services.Auth != nil {
		return s.services.Auth
	}
	return &appauth.Service{}
}

func (s *Server) envSvc() *appenv.Service {
	if s.services != nil && s.services.Env != nil {
		return s.services.Env
	}
	return &appenv.Service{}
}

func (s *Server) tasksSvc() *apptasks.Service {
	if s.services != nil && s.services.Tasks != nil {
		return s.services.Tasks
	}
	return &apptasks.Service{}
}

func (s *Server) workflowsSvc() *appworkflows.Service {
	if s.services != nil && s.services.Workflows != nil {
		return s.services.Workflows
	}
	return &appworkflows.Service{}
}

func (s *Server) approvalsSvc() *appapprovals.Service {
	if s.services != nil && s.services.Approvals != nil {
		return s.services.Approvals
	}
	return &appapprovals.Service{}
}

// writeAppErr writes an application-layer typed error verbatim.
func writeAppErr(w http.ResponseWriter, status int, code, msg string) {
	writeErr(w, status, code, msg)
}

func (s *Server) observabilitySvc() *appobservability.Service {
	if s.services != nil && s.services.Observability != nil {
		return s.services.Observability
	}
	return &appobservability.Service{
		Approvals: s.approvalsSvc(),
		Metrics:   s.metrics, Bus: s.bus,
		QueueDepth:       s.queueDepth,
		PendingApprovals: func() int { return len(s.approvalsSvc().Merged()) },
	}
}

func (s *Server) chatSvc() *appchat.Service {
	if s.services != nil && s.services.Chat != nil {
		return s.services.Chat
	}
	return &appchat.Service{DataDir: s.dataDir, Tasks: s.tasksSvc()}
}

func (s *Server) settingsSvc() *appsettings.Service {
	if s.services != nil && s.services.Settings != nil {
		return s.services.Settings
	}
	return &appsettings.Service{DataDir: s.dataDir}
}
