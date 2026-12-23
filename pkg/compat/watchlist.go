package compat

import "os"

func init() {
	// client-go v0.35+ enables WatchListClient by default, which hangs informers
	// on clusters that do not support WatchList (e.g. Kubernetes < 1.33).
	if _, ok := os.LookupEnv("KUBE_FEATURE_WatchListClient"); !ok {
		_ = os.Setenv("KUBE_FEATURE_WatchListClient", "false")
	}
}
