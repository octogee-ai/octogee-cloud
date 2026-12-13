package gatewayboot

func RunSharedMaintenanceGate(deps *BootDeps, rawGatewayClass string) error {
	if rawGatewayClass != string(GatewayClassShared) {
		return nil
	}
	if deps.FS.Lstat(deps.Paths.SharedMaintenanceMarker) == nil {
		return nil
	}
	script := ResolveEntrypoint(deps.Paths, BootEntrypoints.SharedMaintenanceStartup)
	res, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{script}, SpawnRunOptions{
		Env: cloneEnv(deps.Env),
	})
	if err != nil {
		return err
	}
	if res.Status != 0 {
		return &BootExitError{ExitCode: res.Status}
	}
	return nil
}

func MaybeHandoffX11Desktop(deps *BootDeps, rawGatewayClass string) error {
	if rawGatewayClass != string(GatewayClassIsolated) {
		return nil
	}
	if deps.Env["GATEWAY_COMPUTER_DESKTOP"] != "x11" {
		return nil
	}
	x11Session := deps.Env["OCTOGEE_X11_SESSION"]
	if x11Session == "1" {
		return nil
	}
	if deps.Env["OCTOGEE_CHECKPOINT_SLOT_ID"] != "" {
		gateScript := ResolveEntrypoint(deps.Paths, BootEntrypoints.HobbyCheckpointGate)
		return deps.Execve(deps.Paths.NodeBinary, []string{deps.Paths.NodeBinary, gateScript}, cloneEnv(deps.Env))
	}
	return deps.Execve(deps.Paths.HobbyDesktopBinary, []string{deps.Paths.HobbyDesktopBinary}, cloneEnv(deps.Env))
}
