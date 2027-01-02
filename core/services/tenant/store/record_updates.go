package store

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// What the changes of a record write. Both stores build their updates here, so
// that they differ in how a change is made safe and never in what it says.
// Each function is pure: cur is the record as it is at the moment of the write.

// launchedUpdate launches the order of cur: the status `to`, the purchase c, the
// mark of the launch ("" for the first one), and its announcement is due.
func launchedUpdate(cur *Tenant, to, mark string, c Commerce, now time.Time) bson.D {
	return toAnnounce(withLaunchRun(withLaunchRequest(launchUpdate(c, to, now), c, cur), mark), cur, now)
}

// takenOverUpdate gives the announcement of the launch of cur to the caller. A
// first launch whose workflow is gone gets the mark, which starts a new one.
func takenOverUpdate(cur *Tenant, launched, mark string, c Commerce, now time.Time) bson.D {
	if cur.firstRunGivenUp() {
		return launchedUpdate(cur, launched, mark, c, now)
	}
	return toAnnounce(launchUpdate(c, launched, now), cur, now)
}

// endedUpdate ends the launch of cur.
func endedUpdate(cur *Tenant, to, reason string, now time.Time) bson.D {
	update := takenBackUpdate(to, reason, now)
	if reason == "" || cur.AnnounceBy == nil {
		// The launch came to its end. One that is taken back before its
		// announcement still needs its new workflow.
		update = withField(update, "$unset", "launch_given_up", "")
	}
	return update
}

// takenBackUpdate ends a launch that was not announced. launch_given_up stays:
// the next launch still needs its new workflow.
func takenBackUpdate(to, reason string, now time.Time) bson.D {
	return withField(endLaunchUpdate(to, reason, now), "$unset", "announce_by", "")
}

// announcedUpdate says that the announcement of a launch is out.
func announcedUpdate() bson.D {
	return bson.D{{Key: "$unset", Value: bson.D{{Key: "announce_by", Value: ""}, {Key: "launch_given_up", Value: ""}}}}
}

// givenUpUpdate says that provisioning gave up the launch `run` of cur, and with
// which status (GiveUpLaunch).
func givenUpUpdate(cur *Tenant, run, reason string, is LaunchStatuses, now time.Time) (status string, update bson.D) {
	switch {
	case cur.Status == is.Unpaid:
		return is.Unpaid, withField(endLaunchUpdate(is.Unpaid, reason, now), "$set", "launch_given_up", true)
	case run == "" && cur.AnnounceBy != nil:
		return is.Launched, withField(endLaunchUpdate(is.Launched, "", now), "$set", "launch_given_up", true)
	}
	return is.Failed, withField(takenBackUpdate(is.Failed, reason, now), "$unset", "launch_given_up", "")
}

// deletionFailedUpdate says that an ordered deletion was not carried out.
func deletionFailedUpdate(sentence string, now time.Time) bson.D {
	return bson.D{{Key: "$set", Value: bson.D{
		{Key: "status", Value: "deletion_failed"},
		{Key: "status_message", Value: sentence},
		{Key: "updated_at", Value: now},
	}}}
}

// What an event without the number of its request says about an application.

func appReadyUpdate(appID string) bson.D {
	return bson.D{
		{Key: "$addToSet", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}, {Key: "app_undos." + appID, Value: ""}}},
	}
}

func appRemovedUpdate(appID string) bson.D {
	return bson.D{
		{Key: "$pull", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}, {Key: "app_undos." + appID, Value: ""}}},
	}
}

func appFailedUpdate(appID string) bson.D {
	return bson.D{
		{Key: "$set", Value: bson.D{{Key: "app_states." + appID, Value: "failed"}}},
		{Key: "$unset", Value: bson.D{{Key: "app_undos." + appID, Value: ""}}},
	}
}

// appEventUpdate adds to such an update the time of its event and the results
// that are to be told.
func appEventUpdate(update bson.D, appID string, at time.Time, tell []AppResult, now time.Time) bson.D {
	if len(tell) > 0 {
		update = withField(update, "$push", "app_results", bson.D{{Key: "$each", Value: tell}})
	}
	return withField(withField(update, "$set", appEventTimesField+"."+appID, at), "$set", "updated_at", now)
}
