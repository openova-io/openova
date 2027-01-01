package events

// AppResultPayload is the payload of tenant.app_result.v1: what became of one
// install or uninstall of an app, sent by the tenant service once the
// Organization's record says so. The event has one ID per app and request, so a
// repeated one is the same event. provision.app_ready, app_removed and
// app_failed are what a worker reports; they can come twice, late and against
// each other, and this one does not.
type AppResultPayload struct {
	Outcome string `json:"outcome"` // ready, removed, failed
	AppSlug string `json:"app_slug"`
	AppID   string `json:"app_id,omitempty"`
	Action  string `json:"action,omitempty"` // of a failed one: install, uninstall
	Error   string `json:"error,omitempty"`
}
