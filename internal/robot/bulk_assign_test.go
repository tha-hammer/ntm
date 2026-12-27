package robot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestDecodeBulkAssignTriageValid(t *testing.T) {
	payload := `{"generated_at":"2026-01-19T23:16:00Z","data_hash":"abc","triage":{"meta":{"version":"1","generated_at":"2026-01-19T23:16:00Z","phase2_ready":true,"issue_count":1,"compute_time_ms":12},"quick_ref":{"open_count":1,"actionable_count":1,"blocked_count":0,"in_progress_count":0,"top_picks":[]},"recommendations":[{"id":"bd-1","title":"Test","type":"task","status":"ready","priority":1,"score":0.5,"action":"do","reasons":[]}],"quick_wins":[],"blockers_to_clear":[]}}`

	triage, err := decodeBulkAssignTriage([]byte(payload))
	if err != nil {
		t.Fatalf("decodeBulkAssignTriage failed: %v", err)
	}

	t.Logf("triage parsed: %+v", triage.Triage.Recommendations)
	if len(triage.Triage.Recommendations) != 1 {
		t.Fatalf("expected 1 recommendation, got %d", len(triage.Triage.Recommendations))
	}
	if triage.Triage.Recommendations[0].ID != "bd-1" {
		t.Errorf("expected bead id bd-1, got %q", triage.Triage.Recommendations[0].ID)
	}
}

func TestDecodeBulkAssignTriageInvalid(t *testing.T) {
	_, err := decodeBulkAssignTriage([]byte(`{"triage":`))
	if err == nil {
		t.Fatal("expected error for invalid triage JSON")
	}
	if !strings.Contains(err.Error(), "unexpected end") {
		t.Logf("invalid JSON error: %v", err)
	}
}

func TestBulkAssignImpactStrategySorting(t *testing.T) {
	triage := mockTriage(nil, []bv.BlockerToClear{
		{ID: "bd-1", Title: "A", UnblocksCount: 2},
		{ID: "bd-2", Title: "B", UnblocksCount: 5},
		{ID: "bd-3", Title: "C", UnblocksCount: 3},
	})
	panes := mockPanes("proj", []int{1, 2, 3})
	plan := planBulkAssignFromBV(BulkAssignOptions{Strategy: "impact"}, BulkAssignDependencies{}, panes, triage, nil)

	got := []string{}
	for _, a := range plan.Assignments {
		got = append(got, a.Bead)
	}
	expected := []string{"bd-2", "bd-3", "bd-1"}

	t.Logf("strategy=impact triage blockers=%v", triage.Triage.BlockersToClear)
	t.Logf("expected order=%v actual=%v", expected, got)

	if !reflect.DeepEqual(expected, got) {
		t.Fatalf("impact strategy order mismatch: got %v, want %v", got, expected)
	}
}

func TestBulkAssignReadyStrategyFilters(t *testing.T) {
	recs := []bv.TriageRecommendation{
		{ID: "bd-1", Title: "Open low", Status: "open", Priority: 2},
		{ID: "bd-2", Title: "Blocked", Status: "blocked", Priority: 0},
		{ID: "bd-3", Title: "Ready high", Status: "ready", Priority: 1},
	}
	triage := mockTriage(recs, nil)
	panes := mockPanes("proj", []int{1, 2, 3})
	plan := planBulkAssignFromBV(BulkAssignOptions{Strategy: "ready"}, BulkAssignDependencies{}, panes, triage, nil)

	got := []string{}
	for _, a := range plan.Assignments {
		got = append(got, a.Bead)
	}
	expected := []string{"bd-3", "bd-1"}

	t.Logf("strategy=ready triage recs=%v", recs)
	t.Logf("expected=%v actual=%v", expected, got)

	if !reflect.DeepEqual(expected, got) {
		t.Fatalf("ready strategy order mismatch: got %v, want %v", got, expected)
	}
}

func TestBulkAssignStaleStrategy(t *testing.T) {
	now := time.Date(2026, 1, 20, 1, 0, 0, 0, time.UTC)
	inProgress := []bv.BeadInProgress{
		{ID: "bd-1", Title: "Recent", UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: "bd-2", Title: "Stale", UpdatedAt: now.Add(-48 * time.Hour)},
		{ID: "bd-3", Title: "Oldest", UpdatedAt: now.Add(-72 * time.Hour)},
	}
	panes := mockPanes("proj", []int{1, 2, 3})
	plan := planBulkAssignFromBV(BulkAssignOptions{Strategy: "stale"}, BulkAssignDependencies{}, panes, nil, inProgress)

	got := []string{}
	for _, a := range plan.Assignments {
		got = append(got, a.Bead)
	}
	expected := []string{"bd-3", "bd-2", "bd-1"}

	t.Logf("strategy=stale in_progress=%v", inProgress)
	t.Logf("expected=%v actual=%v", expected, got)

	if !reflect.DeepEqual(expected, got) {
		t.Fatalf("stale strategy order mismatch: got %v, want %v", got, expected)
	}
}

func TestBulkAssignBalancedStrategyMix(t *testing.T) {
	triage := mockTriage(
		[]bv.TriageRecommendation{
			{ID: "bd-r1", Title: "Ready1", Status: "ready", Priority: 1},
			{ID: "bd-r2", Title: "Ready2", Status: "ready", Priority: 2},
		},
		[]bv.BlockerToClear{
			{ID: "bd-i1", Title: "Impact1", UnblocksCount: 5},
			{ID: "bd-i2", Title: "Impact2", UnblocksCount: 3},
		},
	)
	inProgress := []bv.BeadInProgress{
		{ID: "bd-s1", Title: "Stale1", UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "bd-s2", Title: "Stale2", UpdatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
	}
	panes := mockPanes("proj", []int{1, 2, 3, 4, 5, 6})
	plan := planBulkAssignFromBV(BulkAssignOptions{Strategy: "balanced"}, BulkAssignDependencies{}, panes, triage, inProgress)

	got := []string{}
	for _, a := range plan.Assignments {
		got = append(got, a.Bead)
	}
	// Expected interleaving: impact1, ready1, stale1, impact2, ready2, stale2
	expected := []string{"bd-i1", "bd-r1", "bd-s1", "bd-i2", "bd-r2", "bd-s2"}

	t.Logf("strategy=balanced expected=%v actual=%v", expected, got)
	if !reflect.DeepEqual(expected, got) {
		t.Fatalf("balanced strategy order mismatch: got %v, want %v", got, expected)
	}
}

func TestBulkAssignMoreBeadsThanPanes(t *testing.T) {
	panes := mockPanes("proj", []int{1, 2})
	beads := []bulkBead{{ID: "bd-1"}, {ID: "bd-2"}, {ID: "bd-3"}}
	plan := allocateBulkAssignBeads(panes, beads)

	t.Logf("beads=%v panes=%v", beads, panes)
	if len(plan.UnassignedBeads) != 1 {
		t.Fatalf("expected 1 unassigned bead, got %d", len(plan.UnassignedBeads))
	}
	if plan.UnassignedBeads[0] != "bd-3" {
		t.Errorf("expected unassigned bead bd-3, got %v", plan.UnassignedBeads)
	}
}

func TestBulkAssignMorePanesThanBeads(t *testing.T) {
	panes := mockPanes("proj", []int{1, 2, 3})
	beads := []bulkBead{{ID: "bd-1"}}
	plan := allocateBulkAssignBeads(panes, beads)

	t.Logf("beads=%v panes=%v", beads, panes)
	if len(plan.UnassignedPanes) != 2 {
		t.Fatalf("expected 2 unassigned panes, got %d", len(plan.UnassignedPanes))
	}
}

func TestBulkAssignExactCounts(t *testing.T) {
	panes := mockPanes("proj", []int{1, 2})
	beads := []bulkBead{{ID: "bd-1"}, {ID: "bd-2"}}
	plan := allocateBulkAssignBeads(panes, beads)

	t.Logf("beads=%v panes=%v", beads, panes)
	if len(plan.UnassignedBeads) != 0 || len(plan.UnassignedPanes) != 0 {
		t.Fatalf("expected no unassigned items, got beads=%v panes=%v", plan.UnassignedBeads, plan.UnassignedPanes)
	}
}

func TestBulkAssignTemplateSubstitution(t *testing.T) {
	template := "{bead_id}:{bead_title}:{bead_type}:{bead_deps}:{session}:{pane}"
	result := expandBulkAssignTemplate(template, "bd-1", "Title", "task", []string{"bd-2", "bd-3"}, "proj", 2)
	expected := "bd-1:Title:task:bd-2, bd-3:proj:2"

	t.Logf("template=%q result=%q", template, result)
	if result != expected {
		t.Fatalf("template substitution mismatch: got %q want %q", result, expected)
	}
}

func TestBulkAssignTemplateSubstitutionDefaults(t *testing.T) {
	template := "{bead_id}:{bead_type}:{bead_deps}"
	result := expandBulkAssignTemplate(template, "bd-1", "Title", "", nil, "proj", 2)
	expected := "bd-1:unknown:none"

	t.Logf("template=%q result=%q", template, result)
	if result != expected {
		t.Fatalf("default substitution mismatch: got %q want %q", result, expected)
	}
}

func TestBulkAssignTemplateLoadingFromFile(t *testing.T) {
	opts := BulkAssignOptions{PromptTemplatePath: "testdata/bulk_assign_template.txt"}
	deps := bulkAssignDeps(nil)
	deps.ReadFile = func(path string) ([]byte, error) {
		return os.ReadFile(path)
	}
	template, err := loadBulkAssignTemplate(opts, deps)
	if err != nil {
		t.Fatalf("loadBulkAssignTemplate failed: %v", err)
	}

	t.Logf("loaded template=%q", template)
	if !strings.Contains(template, "{bead_id}") {
		t.Fatalf("expected template to contain {bead_id}, got %q", template)
	}
}

// TestLoadBulkAssignTemplatePrecedence verifies the resolution order for the
// dispatch prompt template (#153): explicit --bulk-assign-template path beats a
// configured default file, which beats a configured inline default, which beats
// the built-in const.
func TestLoadBulkAssignTemplatePrecedence(t *testing.T) {
	readers := func(byPath map[string]string) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if content, ok := byPath[path]; ok {
				return []byte(content), nil
			}
			return nil, fmt.Errorf("unexpected ReadFile(%q)", path)
		}
	}

	cases := []struct {
		name string
		opts BulkAssignOptions
		read func(string) ([]byte, error)
		want string
	}{
		{
			name: "explicit path wins over configured defaults",
			opts: BulkAssignOptions{
				PromptTemplatePath:  "explicit.txt",
				DefaultTemplatePath: "configured.txt",
				DefaultTemplate:     "inline default",
			},
			read: readers(map[string]string{"explicit.txt": "explicit template", "configured.txt": "configured template"}),
			want: "explicit template",
		},
		{
			name: "configured file wins over inline default",
			opts: BulkAssignOptions{
				DefaultTemplatePath: "configured.txt",
				DefaultTemplate:     "inline default",
			},
			read: readers(map[string]string{"configured.txt": "configured template"}),
			want: "configured template",
		},
		{
			name: "blank configured file falls through to inline default",
			opts: BulkAssignOptions{
				DefaultTemplatePath: "configured.txt",
				DefaultTemplate:     "inline default",
			},
			read: readers(map[string]string{"configured.txt": "   \n"}),
			want: "inline default",
		},
		{
			name: "inline default used when no files configured",
			opts: BulkAssignOptions{DefaultTemplate: "inline default"},
			want: "inline default",
		},
		{
			name: "built-in const when nothing configured",
			opts: BulkAssignOptions{},
			want: defaultBulkAssignTemplate,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := bulkAssignDeps(nil)
			if tc.read != nil {
				deps.ReadFile = tc.read
			}
			got, err := loadBulkAssignTemplate(tc.opts, deps)
			if err != nil {
				t.Fatalf("loadBulkAssignTemplate failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("template mismatch: got %q want %q", got, tc.want)
			}
		})
	}
}

// TestLoadBulkAssignTemplateConfiguredFileError surfaces a read error for a
// configured default file rather than silently falling back, so a misconfigured
// path is visible to the operator.
func TestLoadBulkAssignTemplateConfiguredFileError(t *testing.T) {
	deps := bulkAssignDeps(nil)
	deps.ReadFile = func(path string) ([]byte, error) {
		return nil, fmt.Errorf("boom")
	}
	_, err := loadBulkAssignTemplate(BulkAssignOptions{DefaultTemplatePath: "missing.txt"}, deps)
	if err == nil {
		t.Fatal("expected error for unreadable configured template file, got nil")
	}
	if !strings.Contains(err.Error(), "missing.txt") {
		t.Fatalf("expected error to mention the path, got %v", err)
	}
}

func TestBulkAssignSequentialDeliveryOrdering(t *testing.T) {
	allocation := `{"2":"bd-2","1":"bd-1"}`
	panes := mockPanes("proj", []int{1, 2})
	callOrder := []string{}
	deps := BulkAssignDependencies{
		FetchBeadTitle: func(_ string, beadID string) (string, error) { return "Title " + beadID, nil },
		Cwd:            func() (string, error) { return "/tmp", nil },
		Now:            func() time.Time { return time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC) },
		ReadFile:       func(path string) ([]byte, error) { return []byte(defaultBulkAssignTemplate), nil },
	}

	plan := planBulkAssignFromAllocation(BulkAssignOptions{}, bulkAssignDeps(&deps), panes, mustParseAllocation(t, allocation))
	output := BulkAssignOutput{Session: "proj"}
	deps.SendKeys = func(paneID, message string, enter bool) error {
		callOrder = append(callOrder, paneID)
		return nil
	}
	applyBulkAssignPlan(BulkAssignOptions{}, bulkAssignDeps(&deps), &output, plan)

	expectedOrder := []string{"proj:1", "proj:2"}
	if !reflect.DeepEqual(callOrder, expectedOrder) {
		t.Fatalf("send order mismatch: got %v want %v", callOrder, expectedOrder)
	}

	t.Logf("expected order=%v actual order=%v", expectedOrder, callOrder)
}

func TestBulkAssignUsesPaneTargetWhenAvailable(t *testing.T) {
	panes := filterBulkAssignPanes([]tmux.Pane{
		{ID: "%11", Index: 1, Title: "proj__cc_1"},
	}, nil)
	plan := allocateBulkAssignBeads(panes, []bulkBead{{ID: "bd-1", Title: "Title1"}})

	var gotTarget string
	deps := BulkAssignDependencies{
		SendKeys: func(paneID, message string, enter bool) error {
			gotTarget = paneID
			return nil
		},
		ReadFile: func(path string) ([]byte, error) { return []byte(defaultBulkAssignTemplate), nil },
	}
	output := BulkAssignOutput{Session: "proj"}
	applyBulkAssignPlan(BulkAssignOptions{}, bulkAssignDeps(&deps), &output, plan)

	if gotTarget != "%11" {
		t.Fatalf("expected send target %%11, got %q", gotTarget)
	}
}

func TestBulkAssignUsesAgentAwareSend(t *testing.T) {
	panes := []bulkPane{
		{Index: 1, AgentType: "codex", Target: "%21"},
	}
	plan := allocateBulkAssignBeads(panes, []bulkBead{{ID: "bd-1", Title: "Title1"}})

	var (
		gotTarget    string
		gotAgentType tmux.AgentType
		fallbackUsed bool
	)
	deps := BulkAssignDependencies{
		SendKeys: func(paneID, message string, enter bool) error {
			fallbackUsed = true
			return nil
		},
		SendKeysForAgent: func(paneID, message string, enter bool, agentType tmux.AgentType) error {
			gotTarget = paneID
			gotAgentType = agentType
			return nil
		},
		ReadFile: func(path string) ([]byte, error) { return []byte(defaultBulkAssignTemplate), nil },
	}
	output := BulkAssignOutput{Session: "proj"}
	applyBulkAssignPlan(BulkAssignOptions{}, bulkAssignDeps(&deps), &output, plan)

	if fallbackUsed {
		t.Fatal("expected agent-aware send path, but fallback SendKeys was used")
	}
	if gotTarget != "%21" {
		t.Fatalf("expected send target %%21, got %q", gotTarget)
	}
	if gotAgentType != tmux.AgentCodex {
		t.Fatalf("expected codex agent type, got %q", gotAgentType)
	}
}

func TestBulkAssignCustomSendKeysStillWorksWithoutAgentAwareStub(t *testing.T) {
	panes := []bulkPane{
		{Index: 1, AgentType: "codex", Target: "%31"},
	}
	plan := allocateBulkAssignBeads(panes, []bulkBead{{ID: "bd-1", Title: "Title1"}})

	var (
		gotTarget string
		gotEnter  bool
		gotCalls  int
	)
	deps := BulkAssignDependencies{
		SendKeys: func(paneID, message string, enter bool) error {
			gotTarget = paneID
			gotEnter = enter
			gotCalls++
			return nil
		},
		ReadFile: func(path string) ([]byte, error) { return []byte(defaultBulkAssignTemplate), nil },
	}
	output := BulkAssignOutput{Session: "proj"}
	applyBulkAssignPlan(BulkAssignOptions{}, bulkAssignDeps(&deps), &output, plan)

	if gotCalls != 1 {
		t.Fatalf("expected custom SendKeys to be called once, got %d", gotCalls)
	}
	if gotTarget != "%31" {
		t.Fatalf("expected send target %%31, got %q", gotTarget)
	}
	if !gotEnter {
		t.Fatal("expected enter=true for bulk assign prompt send")
	}
	if output.Assignments[0].Status != "assigned" {
		t.Fatalf("expected assigned status, got %q", output.Assignments[0].Status)
	}
}

func TestBulkAssignFailedDelivery(t *testing.T) {
	panes := mockPanes("proj", []int{1, 2})
	beads := []bulkBead{{ID: "bd-1", Title: "Title1"}, {ID: "bd-2", Title: "Title2"}}
	plan := allocateBulkAssignBeads(panes, beads)

	deps := BulkAssignDependencies{
		SendKeys: func(paneID, message string, enter bool) error {
			if paneID == "proj:2" {
				return errors.New("send failed")
			}
			return nil
		},
		ReadFile: func(path string) ([]byte, error) { return []byte(defaultBulkAssignTemplate), nil },
	}
	output := BulkAssignOutput{Session: "proj"}
	applyBulkAssignPlan(BulkAssignOptions{}, bulkAssignDeps(&deps), &output, plan)

	if output.Summary.Failed != 1 {
		t.Fatalf("expected 1 failed assignment, got %d", output.Summary.Failed)
	}
	if output.Assignments[1].Status != "failed" {
		t.Fatalf("expected failed status, got %q", output.Assignments[1].Status)
	}

	t.Logf("output=%+v", output)
}

func TestBulkAssignDryRunSkipsPromptSend(t *testing.T) {
	panes := mockPanes("proj", []int{1})
	beads := []bulkBead{{ID: "bd-1", Title: "Title1"}}
	plan := allocateBulkAssignBeads(panes, beads)

	sent := false
	deps := BulkAssignDependencies{
		SendKeys: func(paneID, message string, enter bool) error {
			sent = true
			return nil
		},
		ReadFile: func(path string) ([]byte, error) { return []byte(defaultBulkAssignTemplate), nil },
	}

	output := BulkAssignOutput{Session: "proj"}
	applyBulkAssignPlan(BulkAssignOptions{DryRun: true}, bulkAssignDeps(&deps), &output, plan)

	if sent {
		t.Fatal("expected no send calls in dry run")
	}
	if output.Assignments[0].PromptSent {
		t.Fatal("expected prompt_sent false in dry run")
	}

	t.Logf("dry-run output=%+v", output)
}

func TestBulkAssignAllocationParsing(t *testing.T) {
	allocation := `{"1":"bd-1","2":"bd-2"}`
	parsed, err := parseBulkAssignAllocation(allocation)
	if err != nil {
		t.Fatalf("parseBulkAssignAllocation failed: %v", err)
	}

	t.Logf("parsed allocation=%v", parsed)
	if parsed[1] != "bd-1" || parsed[2] != "bd-2" {
		t.Fatalf("unexpected allocation map: %v", parsed)
	}
}

func TestBulkAssignAllocationInvalidJSON(t *testing.T) {
	_, err := parseBulkAssignAllocation("not json")
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestBulkAssignSkipPanesParsing(t *testing.T) {
	values, err := parseBulkAssignSkipPanes("1, 3,5")
	if err != nil {
		t.Fatalf("parseBulkAssignSkipPanes failed: %v", err)
	}
	sort.Ints(values)
	expected := []int{1, 3, 5}
	if !reflect.DeepEqual(values, expected) {
		t.Fatalf("skip panes mismatch: got %v want %v", values, expected)
	}
}

func TestParseBulkAssignSkipPanes_EdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []int
		wantErr bool
	}{
		{"empty string", "", nil, false},
		{"whitespace only", "   ", nil, false},
		{"single value", "5", []int{5}, false},
		{"with empty parts", "1,,3", []int{1, 3}, false},
		{"trailing comma", "1,2,", []int{1, 2}, false},
		{"leading comma", ",1,2", []int{1, 2}, false},
		{"negative value", "-1,2", []int{-1, 2}, false}, // Negative values are valid pane indices
		{"non-numeric", "abc", nil, true},
		{"mixed valid invalid", "1,abc,3", nil, true},
		{"zero value", "0", []int{0}, false},
		{"spaces around values", " 1 , 2 , 3 ", []int{1, 2, 3}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseBulkAssignSkipPanes(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseBulkAssignSkipPanes(%q) expected error, got nil", tt.input)
				}
				return
			}
			if err != nil {
				t.Errorf("parseBulkAssignSkipPanes(%q) unexpected error: %v", tt.input, err)
				return
			}
			sort.Ints(got)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseBulkAssignSkipPanes(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestBulkAssignSkipPanesApplied(t *testing.T) {
	panes := []tmux.Pane{
		{Index: 1, Title: "proj__cc_1"},
		{Index: 2, Title: "proj__cc_2"},
		{Index: 3, Title: "proj__cc_3"},
	}
	filtered := filterBulkAssignPanes(panes, []int{2})

	got := []int{}
	for _, pane := range filtered {
		got = append(got, pane.Index)
	}
	sort.Ints(got)
	expected := []int{1, 3}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("filtered panes mismatch: got %v want %v", got, expected)
	}

	t.Logf("filtered panes=%v", got)
}

func TestBulkAssignEmptySession(t *testing.T) {
	triage := mockTriage([]bv.TriageRecommendation{{ID: "bd-1", Title: "Test", Status: "ready", Priority: 1}}, nil)
	plan := planBulkAssignFromBV(BulkAssignOptions{Strategy: "ready"}, BulkAssignDependencies{}, nil, triage, nil)

	if len(plan.Assignments) != 0 {
		t.Fatalf("expected no assignments, got %d", len(plan.Assignments))
	}
	if len(plan.UnassignedBeads) != 1 {
		t.Fatalf("expected 1 unassigned bead, got %v", plan.UnassignedBeads)
	}

	t.Logf("plan=%+v", plan)
}

func TestBulkAssignControlPaneOnly(t *testing.T) {
	panes := []tmux.Pane{{Index: 0, Title: "proj__user_0"}}
	filtered := filterBulkAssignPanes(panes, nil)

	if len(filtered) != 0 {
		t.Fatalf("expected 0 agent panes, got %d", len(filtered))
	}
}

func TestBulkAssignFilterPrefersParsedPaneType(t *testing.T) {
	panes := []tmux.Pane{
		{Index: 1, ID: "%1", Title: "scratch", Type: tmux.AgentClaude},
		{Index: 2, ID: "%2", Title: "claude_notes", Type: tmux.AgentUser},
	}

	filtered := filterBulkAssignPanes(panes, nil)
	if len(filtered) != 1 {
		t.Fatalf("expected 1 agent pane, got %d", len(filtered))
	}
	if filtered[0].Target != "%1" || filtered[0].AgentType != "claude" {
		t.Fatalf("filtered pane = %+v, want target %%1 type claude", filtered[0])
	}
}

func TestBulkAssignInvalidBeadIDInAllocation(t *testing.T) {
	allocation := map[int]string{1: "bd-missing"}
	panes := mockPanes("proj", []int{1})
	deps := BulkAssignDependencies{
		FetchBeadTitle: func(_ string, beadID string) (string, error) {
			return "", fmt.Errorf("bead %s not found", beadID)
		},
		Cwd: func() (string, error) { return "/tmp", nil },
	}

	plan := planBulkAssignFromAllocation(BulkAssignOptions{}, bulkAssignDeps(&deps), panes, allocation)
	if plan.Assignments[0].Status != "failed" {
		t.Fatalf("expected failed status, got %q", plan.Assignments[0].Status)
	}

	t.Logf("assignment=%+v", plan.Assignments[0])
}

func TestBulkAssignBVFailure(t *testing.T) {
	deps := BulkAssignDependencies{
		FetchTriage: func(_ string) (*bv.TriageResponse, error) {
			return nil, errors.New("bv failed")
		},
		FetchInProgress: func(_ string, _ int) ([]bv.BeadInProgress, error) {
			return nil, nil
		},
		ListPanes: func(_ string) ([]tmux.Pane, error) {
			return mockTmuxPanesForList([]int{1}), nil
		},
		Now: func() time.Time { return time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC) },
		Cwd: func() (string, error) { return "/tmp", nil },
	}

	output, err := captureStdout(t, func() error {
		return PrintBulkAssign(BulkAssignOptions{Session: "proj", FromBV: true, Deps: &deps})
	})
	if err != nil {
		t.Fatalf("PrintBulkAssign returned error: %v", err)
	}

	var result BulkAssignOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}
	if result.Success {
		t.Fatal("expected success=false when bv triage fails")
	}
	if result.ErrorCode != ErrCodeInternalError {
		t.Fatalf("expected error_code %s, got %s", ErrCodeInternalError, result.ErrorCode)
	}
	if !strings.Contains(result.Error, "bv triage failed") {
		t.Fatalf("expected error to mention triage failure, got: %s", result.Error)
	}
}

func TestBulkAssignLargeTriage(t *testing.T) {
	var recs []bv.TriageRecommendation
	for i := 0; i < 120; i++ {
		recs = append(recs, bv.TriageRecommendation{
			ID:       fmt.Sprintf("bd-%03d", i),
			Title:    fmt.Sprintf("Task %d", i),
			Status:   "ready",
			Priority: i % 5,
		})
	}
	triage := mockTriage(recs, nil)
	panes := mockPanes("proj", []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	plan := planBulkAssignFromBV(BulkAssignOptions{Strategy: "ready"}, BulkAssignDependencies{}, panes, triage, nil)

	if len(plan.Assignments) != 10 {
		t.Fatalf("expected 10 assignments, got %d", len(plan.Assignments))
	}
	if len(plan.UnassignedBeads) != 110 {
		t.Fatalf("expected 110 unassigned beads, got %d", len(plan.UnassignedBeads))
	}

	t.Logf("assignments=%d unassigned=%d", len(plan.Assignments), len(plan.UnassignedBeads))
}

func TestBulkAssignConcurrentSafety(t *testing.T) {
	triage := mockTriage([]bv.TriageRecommendation{{ID: "bd-1", Title: "Test", Status: "ready", Priority: 1}}, nil)
	inProgress := []bv.BeadInProgress{{ID: "bd-2", Title: "Stale", UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}
	candidates := buildBulkAssignCandidates(triage, inProgress)
	before := candidates

	_ = selectBalancedBeads(candidates)
	if !reflect.DeepEqual(before, candidates) {
		t.Fatalf("expected candidates to remain unchanged")
	}
}

// helpers

func mockTriage(recs []bv.TriageRecommendation, blockers []bv.BlockerToClear) *bv.TriageResponse {
	return &bv.TriageResponse{
		Triage: bv.TriageData{
			Recommendations: recs,
			BlockersToClear: blockers,
		},
	}
}

func mockPanes(session string, indices []int) []bulkPane {
	panes := make([]bulkPane, 0, len(indices))
	for _, idx := range indices {
		panes = append(panes, bulkPane{Index: idx, AgentType: "claude"})
	}
	sort.Slice(panes, func(i, j int) bool { return panes[i].Index < panes[j].Index })
	return panes
}

func mockTmuxPanesForList(indices []int) []tmux.Pane {
	panes := make([]tmux.Pane, 0, len(indices))
	for _, idx := range indices {
		panes = append(panes, tmux.Pane{Index: idx, Title: fmt.Sprintf("proj__cc_%d", idx)})
	}
	return panes
}

func mustParseAllocation(t *testing.T, allocation string) map[int]string {
	parsed, err := parseBulkAssignAllocation(allocation)
	if err != nil {
		t.Fatalf("allocation parse failed: %v", err)
	}
	return parsed
}

func osReadFile(path string) ([]byte, error) {
	return osReadFileImpl(path)
}

var osReadFileImpl = func(path string) ([]byte, error) {
	return os.ReadFile(path)
}

// stubBdOutput puts a bd on PATH that prints output and records its arguments.
func stubBdOutput(t *testing.T, output string) (argsFile string) {
	t.Helper()
	bin := t.TempDir()
	argsFile = filepath.Join(bin, "args")
	outFile := filepath.Join(bin, "out.json")
	if err := os.WriteFile(outFile, []byte(output), 0644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" > '%s'\ncat '%s'\n", argsFile, outFile)
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

func TestFetchBeadDetailsReadsBlockersFromBd(t *testing.T) {
	stubBdOutput(t, `[{"id":"bd-1","title":"Build it","issue_type":"task","dependencies":[
		{"id":"bd-3","dependency_type":"blocks"},
		{"id":"bd-2","dependency_type":"blocks"},
		{"id":"bd-9","dependency_type":"related"}
	]}]`)

	got, err := fetchBeadDetails(t.TempDir(), "bd-1")
	if err != nil {
		t.Fatal(err)
	}
	want := BeadDetails{Title: "Build it", Type: "task", Dependencies: []string{"bd-2", "bd-3"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestGatherClaimActivityAsksBdForAllIssues(t *testing.T) {
	now := time.Now().UTC()
	argsFile := stubBdOutput(t, fmt.Sprintf(`[{"id":"bd-1","updated_at":%q}]`, now.Format(time.RFC3339)))

	got := gatherClaimActivity(t.TempDir(), "pane", time.Hour, now)
	if !got.anyLabeledBead || got.claimsInWindow != 1 {
		t.Fatalf("got %+v, want one labeled bead changed in the window", got)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(args)), "list --label pane --all --limit 0 --json"; got != want {
		t.Fatalf("bd args = %q, want %q", got, want)
	}
}
