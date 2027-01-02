package controller

import (
	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// ownValuePaths are the values this controller writes into every release of an
// Application itself, whatever the Application's parameters hold there. A value
// it writes into one leg alone (the standby's) is not among them: what the
// parameters say there reaches the other leg.
//
// A parameter at or below one of them reaches no chart, so nobody is asked who
// wrote it (judgeOrigin). A value the controller starts to write belongs here
// in the same change: TestOwnValuePaths compares the list with the releases.
func (r *Reconciler) ownValuePaths(parameters map[string]interface{}) []string {
	paths := []string{
		topo.TopologyValuesKey + ".topology",
		topo.TopologyValuesKey + ".application",
		topo.TopologyValuesKey + ".endpoints",
		topo.TopologyValuesKey + ".identity",
	}
	if r.Cfg.OpenBaoListenerStage != "" {
		paths = append(paths, "global.openbaoListenerStage")
	}
	if len(topo.BackupAliases(parameters)) > 0 {
		paths = append(paths, "backup.objectStore")
	}
	return paths
}

// atOrBelowAny reports whether path is one of paths or lies inside one.
func atOrBelowAny(path string, paths []string) bool {
	for _, p := range paths {
		if validate.AtOrBelow(path, p) {
			return true
		}
	}
	return false
}
