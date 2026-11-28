//go:build rasterbar && !linux

package rasterbar

import "errors"

var errMaintenanceUnsupported = errors.New("library maintenance is not supported on this platform")

func verifyManifestIdentities(detachManifest) error             { return errMaintenanceUnsupported }
func confirmMaintenanceUnchanged(maintenancePath, string) error { return errMaintenanceUnsupported }
func safeMaintenanceUnlink(maintenancePath, string) error       { return errMaintenanceUnsupported }
func restoreMaintenanceStage(maintenancePath, string) error     { return errMaintenanceUnsupported }
