package gpu

// workspaceNamespace is the namespace of the hub, the workspace pods, GPU kernels, jobs and files pods.
func (s *Service) workspaceNamespace() string {
	if s.cfg.WorkspaceNamespace == "" { // a Service not made by newService (tests)
		return DefaultWorkspaceNamespace
	}
	return s.cfg.WorkspaceNamespace
}
