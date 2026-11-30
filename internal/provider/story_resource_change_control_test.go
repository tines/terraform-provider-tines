package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/tines/go-sdk/tines"
)

func TestStoryUpdateWithChangeControl(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		prepare func(*storyResourceModel)
		method  string
		path    string
	}{
		{
			name:    "move to a folder",
			prepare: func(plan *storyResourceModel) { plan.FolderID = types.Int64Value(4) },
			method:  http.MethodPut,
			path:    "/api/v1/stories/1",
		},
		{
			name: "import new storyboard content",
			prepare: func(plan *storyResourceModel) {
				plan.Data = types.StringValue(`{"name":"Story","guid":"live","description":"Imported description"}`)
			},
			method: http.MethodPost,
			path:   "/api/v1/stories/import",
		},
		{
			name:    "reject a draft-only configuration change",
			prepare: func(plan *storyResourceModel) { plan.Description = types.StringValue("New description") },
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			live := tines.Story{
				ID: 1, TeamID: 2, FolderID: 3, Name: "Story", Description: "Live description",
				Mode: "LIVE", Guid: "live", UserID: 10, ChangeControlEnabled: true,
				CreatedAt: "2024-01-01T00:00:00Z", EditedAt: "2024-02-01T00:00:00Z",
			}
			draft := live
			draft.Mode, draft.Guid, draft.UserID = "TEST", "draft", 20
			draft.CreatedAt, draft.EditedAt = "2026-01-01T00:00:00Z", "2026-02-01T00:00:00Z"
			draft.Description = "Draft description"

			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, req.Method+" "+req.URL.Path)
				var result tines.Story
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/stories/1":
					result = live
				case req.Method == scenario.method && req.URL.Path == scenario.path:
					if req.Method == http.MethodPut {
						var payload map[string]json.RawMessage
						if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
							t.Error(err)
						}
						if len(payload) != 1 || string(payload["folder_id"]) != "4" {
							t.Errorf("folder update sent %v, want only folder_id = 4", payload)
						}
						live.FolderID, draft.FolderID = 4, 4
					}
					result = draft
				default:
					http.NotFound(w, req)
					return
				}
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()

			client, err := tines.NewClient(tines.SetTenantUrl(server.URL), tines.SetApiKey("test"))
			if err != nil {
				t.Fatal(err)
			}
			story := storyResource{client: client}
			var schema resource.SchemaResponse
			story.Schema(ctx, resource.SchemaRequest{}, &schema)
			var prior storyResourceModel
			if diags := story.convertStoryToPlan(ctx, &prior, &live); diags.HasError() {
				t.Fatal(diags)
			}
			state := tfsdk.State{Schema: schema.Schema}
			if diags := state.Set(ctx, prior); diags.HasError() {
				t.Fatal(diags)
			}
			plan := prior
			scenario.prepare(&plan)
			planState := tfsdk.State{Schema: schema.Schema}
			if diags := planState.Set(ctx, plan); diags.HasError() {
				t.Fatal(diags)
			}

			update := resource.UpdateResponse{State: state}
			story.Update(ctx, resource.UpdateRequest{
				Plan: tfsdk.Plan{Schema: schema.Schema, Raw: planState.Raw}, State: state,
			}, &update)
			mu.Lock()
			defer mu.Unlock()
			if scenario.method == "" {
				errs := update.Diagnostics.Errors()
				if len(errs) != 1 || errs[0].Summary() != "Story setting requires a draft" || len(requests) != 0 {
					t.Fatalf("expected a draft diagnostic before sending any request, got %v and %v", errs, requests)
				}
				return
			}
			if update.Diagnostics.HasError() {
				t.Fatal(update.Diagnostics)
			}
			if len(requests) != 2 || requests[0] != scenario.method+" "+scenario.path || requests[1] != "GET /api/v1/stories/1" {
				t.Fatalf("expected a write followed by a live read, got %v", requests)
			}

			var applied storyResourceModel
			if diags := update.State.Get(ctx, &applied); diags.HasError() {
				t.Fatal(diags)
			}
			if !applied.ID.Equal(prior.ID) || !applied.Guid.Equal(prior.Guid) ||
				!applied.UserID.Equal(prior.UserID) || !applied.CreatedAt.Equal(prior.CreatedAt) ||
				!applied.EditedAt.Equal(prior.EditedAt) || !applied.Mode.Equal(prior.Mode) ||
				!applied.Description.Equal(prior.Description) {
				t.Fatalf("saved draft metadata when live metadata was expected: %+v", applied)
			}
			if !applied.FolderID.Equal(plan.FolderID) || !applied.Data.Equal(plan.Data) {
				t.Fatalf("saved folder_id %v and data %v, want %v and %v", applied.FolderID, applied.Data, plan.FolderID, plan.Data)
			}
		})
	}
}
