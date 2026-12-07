package activity_test

import (
	"testing"

	"github.com/moooyo/goby/internal/activity"
)

func TestUserDeletionAndLibraryUpdatedActivityConstraints(t *testing.T) {
	ctx, pool := activityIntegrationPool(t, true)
	insertActivityEvent(t, ctx, pool, activityTestEvent("retained-user-update"))
	event := activityTestEvent("deleted-user")
	event.Action, event.Count = activity.ActionUserDeleted, 1
	insertActivityEvent(t, ctx, pool, event)
	page := queryActivityPage(t, ctx, pool, activity.QueryOptions{Action: activity.ActionUserDeleted, ActorID: event.Actor.ID})
	if page.TotalRecordCount != 1 || len(page.Items) != 1 || page.Items[0].Action != activity.ActionUserDeleted ||
		page.Items[0].Name != "User deleted" || page.Items[0].Resource != event.Resource || page.Items[0].Revision != event.Revision {
		t.Fatal("deletion action filtering or public query metadata is incorrect")
	}
	if legacy := queryActivityPage(t, ctx, pool, activity.QueryOptions{Action: activity.ActionUserUpdated}); legacy.TotalRecordCount != 1 {
		t.Fatal("deletion action filtering changed the existing update action")
	}
	libraryEvent := activityTestEvent("edited-library")
	libraryEvent.Action = activity.ActionLibraryUpdated
	libraryEvent.Resource = activity.Resource{Kind: activity.ResourceLibrary, ID: "edited-library"}
	libraryEvent.Revision, libraryEvent.Count = 8, 2
	insertActivityEvent(t, ctx, pool, libraryEvent)
	libraryPage := queryActivityPage(t, ctx, pool, activity.QueryOptions{Action: activity.ActionLibraryUpdated})
	if libraryPage.TotalRecordCount != 1 || len(libraryPage.Items) != 1 ||
		libraryPage.Items[0].Resource != libraryEvent.Resource || libraryPage.Items[0].Revision != 8 {
		t.Fatal("the declared library edit action did not preserve its resource and revision")
	}
	bad := beginActivityTransaction(t, ctx, pool)
	libraryEvent.Resource.Kind = activity.ResourceUser
	if err := activity.Record(ctx, bad, libraryEvent); err == nil {
		t.Fatal("the library edit action accepted a user resource")
	}
	if err := bad.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}
