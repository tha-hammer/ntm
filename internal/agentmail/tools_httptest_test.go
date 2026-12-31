package agentmail

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mockMCPHandler returns an http.Handler that dispatches JSON-RPC tools/call
// requests to tool-specific handlers. Each handler receives the raw arguments
// map and returns a JSON-encodable result or an error string.
func mockMCPHandler(t *testing.T, handlers map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError)) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
			return
		}

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Method == "tools/call" {
			params, _ := req.Params.(map[string]interface{})
			toolName, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]interface{})

			handler, ok := handlers[toolName]
			if !ok {
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &JSONRPCError{Code: -32601, Message: "unknown tool: " + toolName},
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			result, rpcErr := handler(args)
			if rpcErr != nil {
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   rpcErr,
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			resultJSON, _ := json.Marshal(result)
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(resultJSON),
			}
			json.NewEncoder(w).Encode(resp)
			return
		}

		if req.Method == "resources/read" {
			params, _ := req.Params.(map[string]interface{})
			uri, _ := params["uri"].(string)

			handler, ok := handlers["resource:"+uri]
			if !ok {
				// Default: return not-found style error
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &JSONRPCError{Code: -32602, Message: "resource not found: " + uri},
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			result, rpcErr := handler(nil)
			if rpcErr != nil {
				resp := JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   rpcErr,
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			resultJSON, _ := json.Marshal(result)
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  json.RawMessage(resultJSON),
			}
			json.NewEncoder(w).Encode(resp)
			return
		}

		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &JSONRPCError{Code: -32601, Message: "unknown method: " + req.Method},
		}
		json.NewEncoder(w).Encode(resp)
	})
}

func TestEnsureProject(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"ensure_project": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			key, _ := args["human_key"].(string)
			return Project{
				ID:       1,
				Slug:     "ntm",
				HumanKey: key,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	project, err := c.EnsureProject(context.Background(), "/data/projects/ntm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if project.Slug != "ntm" {
		t.Errorf("slug = %q, want ntm", project.Slug)
	}
	if project.HumanKey != "/data/projects/ntm" {
		t.Errorf("human_key = %q, want /data/projects/ntm", project.HumanKey)
	}
}

func TestEnsureProject_Error(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"ensure_project": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return nil, &JSONRPCError{Code: -32000, Message: "project creation failed"}
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.EnsureProject(context.Background(), "/bad")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestCreateAgentIdentity(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"create_agent_identity": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return Agent{
				ID:      42,
				Name:    "GreenCastle",
				Program: args["program"].(string),
				Model:   args["model"].(string),
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agent, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
		ProjectKey:      "/test",
		Program:         "claude-code",
		Model:           "opus-4.5",
		Name:            "GreenCastle",
		TaskDescription: "testing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agent.Name != "GreenCastle" {
		t.Errorf("name = %q, want GreenCastle", agent.Name)
	}
	if agent.Program != "claude-code" {
		t.Errorf("program = %q, want claude-code", agent.Program)
	}
}

func TestWhois(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"whois": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return Agent{
				ID:              10,
				Name:            args["agent_name"].(string),
				Program:         "claude-code",
				Model:           "opus-4.5",
				TaskDescription: "test coverage",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agent, err := c.Whois(context.Background(), "/test", "BlueLake", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if agent.Name != "BlueLake" {
		t.Errorf("name = %q, want BlueLake", agent.Name)
	}
}

func TestSendMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"send_message": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return SendResult{
				Deliveries: []MessageDelivery{
					{Project: "ntm", Payload: &Message{ID: 100, Subject: args["subject"].(string)}},
				},
				Count: 1,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	convertImages := true
	result, err := c.SendMessage(context.Background(), SendMessageOptions{
		ProjectKey:    "/test",
		SenderName:    "TestAgent",
		To:            []string{"BlueLake"},
		Subject:       "Hello",
		BodyMD:        "Test body",
		CC:            []string{"RedStone"},
		BCC:           []string{"GreenCastle"},
		Importance:    "high",
		AckRequired:   true,
		ThreadID:      "thread-1",
		ConvertImages: &convertImages,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Count != 1 {
		t.Errorf("count = %d, want 1", result.Count)
	}
	if result.Deliveries[0].Payload.Subject != "Hello" {
		t.Errorf("subject = %q, want Hello", result.Deliveries[0].Payload.Subject)
	}
}

func TestReplyMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"reply_message": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return Message{
				ID:      200,
				Subject: "Re: Hello",
				BodyMD:  args["body_md"].(string),
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	msg, err := c.ReplyMessage(context.Background(), ReplyMessageOptions{
		ProjectKey:    "/test",
		MessageID:     100,
		SenderName:    "TestAgent",
		BodyMD:        "Reply body",
		To:            []string{"BlueLake"},
		CC:            []string{"RedStone"},
		BCC:           []string{"GreenCastle"},
		SubjectPrefix: "RE:",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg.ID != 200 {
		t.Errorf("msg.ID = %d, want 200", msg.ID)
	}
	if msg.BodyMD != "Reply body" {
		t.Errorf("body = %q, want Reply body", msg.BodyMD)
	}
}

func TestMarkMessageRead(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"mark_message_read": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"message_id": args["message_id"],
				"read":       true,
				"read_at":    "2026-01-02T03:04:05Z",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.MarkMessageRead(context.Background(), "/test", "BlueLake", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Read {
		t.Fatal("expected read=true")
	}
	if result.MessageID != 42 {
		t.Fatalf("message_id = %d, want 42", result.MessageID)
	}
	if result.ReadAt == nil || result.ReadAt.Time.IsZero() {
		t.Fatal("expected read_at timestamp")
	}
}

func TestAcknowledgeMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"acknowledge_message": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"message_id":      args["message_id"],
				"acknowledged":    true,
				"acknowledged_at": "2026-01-02T03:04:05Z",
				"read_at":         "2026-01-02T03:00:00Z",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.AcknowledgeMessage(context.Background(), "/test", "BlueLake", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Acknowledged {
		t.Fatal("expected acknowledged=true")
	}
	if result.MessageID != 42 {
		t.Fatalf("message_id = %d, want 42", result.MessageID)
	}
	if result.AcknowledgedAt == nil || result.AcknowledgedAt.Time.IsZero() {
		t.Fatal("expected acknowledged_at timestamp")
	}
}

func TestRequestContact(t *testing.T) {
	t.Parallel()

	expiresAt := "2026-03-22T12:34:56Z"

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"request_contact": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactRequestResult{
				Status: "pending",
				Link: &ContactLink{
					FromAgent: "TestAgent",
					ToAgent:   "BlueLake",
					Status:    "pending",
				},
				ExpiresTS: &expiresAt,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RequestContact(context.Background(), RequestContactOptions{
		ProjectKey: "/test",
		FromAgent:  "TestAgent",
		ToAgent:    "BlueLake",
		ToProject:  "/other",
		Reason:     "coordination",
		TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "pending" {
		t.Errorf("status = %q, want pending", result.Status)
	}
	if result.Link == nil || result.Link.ToAgent != "BlueLake" {
		t.Fatalf("unexpected link = %#v", result.Link)
	}
	if result.ExpiresTS == nil || *result.ExpiresTS != expiresAt {
		t.Fatalf("expires_ts = %#v, want %q", result.ExpiresTS, expiresAt)
	}
}

func TestRespondContact(t *testing.T) {
	t.Parallel()

	expiresAt := "2026-03-23T00:00:00Z"

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"respond_contact": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactRespondResult{
				Status: "approved",
				Link: &ContactLink{
					FromAgent: "TestAgent",
					ToAgent:   "BlueLake",
					Status:    "approved",
				},
				ExpiresTS: &expiresAt,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RespondContact(context.Background(), RespondContactOptions{
		ProjectKey: "/test",
		ToAgent:    "BlueLake",
		FromAgent:  "TestAgent",
		Accept:     true,
		TTLSeconds: 7200,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "approved" {
		t.Fatalf("status = %q, want approved", result.Status)
	}
	if result.Link == nil || result.Link.ToAgent != "BlueLake" {
		t.Fatalf("unexpected link = %#v", result.Link)
	}
	if result.ExpiresTS == nil || *result.ExpiresTS != expiresAt {
		t.Fatalf("expires_ts = %#v, want %q", result.ExpiresTS, expiresAt)
	}
}

func TestListContacts(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"list_contacts": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return []ContactLink{
				{FromAgent: "TestAgent", ToAgent: "BlueLake", Status: "approved"},
				{FromAgent: "TestAgent", ToAgent: "RedStone", Status: "pending"},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	contacts, err := c.ListContacts(context.Background(), "/test", "TestAgent")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(contacts) != 2 {
		t.Fatalf("len(contacts) = %d, want 2", len(contacts))
	}
	if contacts[0].ToAgent != "BlueLake" {
		t.Errorf("contacts[0].ToAgent = %q, want BlueLake", contacts[0].ToAgent)
	}
}

func TestSearchMessages(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"search_messages": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"result": []SearchResult{
					{ID: 1, Subject: "Build plan", From: "BlueLake"},
					{ID: 2, Subject: "Build update", From: "RedStone"},
				},
				"assistance": "use recency ranking for recent activity",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	results, err := c.SearchMessages(context.Background(), SearchOptions{
		ProjectKey: "/test",
		Query:      "build",
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
}

func TestSummarizeThread(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: ThreadSummary{
					Participants: []string{"BlueLake", "RedStone"},
					KeyPoints:    []string{"Discussed build plan"},
					ActionItems:  []string{"Write tests"},
				},
				Examples: []InboxMessage{
					{ID: 1, Subject: "Build plan"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	trueVal := true
	result, err := c.SummarizeThread(context.Background(), SummarizeThreadOptions{
		ProjectKey:      "/test",
		ThreadID:        "TKT-123",
		IncludeExamples: &trueVal,
		LLMMode:         &trueVal,
		LLMModel:        "opus-4.5",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ThreadID != "TKT-123" {
		t.Errorf("thread_id = %q, want TKT-123", result.ThreadID)
	}
	if len(result.Summary.Participants) != 2 {
		t.Errorf("len(participants) = %d, want 2", len(result.Summary.Participants))
	}
	if len(result.Examples) != 1 {
		t.Fatalf("len(examples) = %d, want 1", len(result.Examples))
	}
	if got, ok := receivedArgs["include_examples"]; !ok {
		t.Fatal("expected include_examples argument to be forwarded")
	} else if got != true {
		t.Fatalf("include_examples = %#v, want true", got)
	}
}

func TestSummarizeThread_ForwardsExplicitFalseLLMMode(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: ThreadSummary{
					Participants: []string{"BlueLake"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	falseVal := false
	_, err := c.SummarizeThread(context.Background(), SummarizeThreadOptions{
		ProjectKey:      "/test",
		ThreadID:        "TKT-456",
		IncludeExamples: &falseVal,
		LLMMode:         &falseVal,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, ok := receivedArgs["llm_mode"]; !ok {
		t.Fatal("expected llm_mode argument to be forwarded")
	} else if got != false {
		t.Fatalf("llm_mode = %#v, want false", got)
	}
}

func TestSummarizeThread_OmitsIncludeExamplesWhenUnset(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: ThreadSummary{
					Participants: []string{"BlueLake"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.SummarizeThread(context.Background(), SummarizeThreadOptions{
		ProjectKey: "/test",
		ThreadID:   "TKT-789",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := receivedArgs["include_examples"]; ok {
		t.Fatal("did not expect include_examples argument when unset")
	}
}

func TestReservePaths(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"file_reservation_paths": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ReservationResult{
				Granted: []FileReservation{
					{ID: 1, PathPattern: "internal/agentmail/*", AgentName: "TestAgent", Exclusive: true},
				},
				Conflicts: nil,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ReservePaths(context.Background(), FileReservationOptions{
		ProjectKey: "/test",
		AgentName:  "TestAgent",
		Paths:      []string{"internal/agentmail/*"},
		TTLSeconds: 3600,
		Exclusive:  true,
		Reason:     "testing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Granted) != 1 {
		t.Fatalf("len(granted) = %d, want 1", len(result.Granted))
	}
	if result.Granted[0].PathPattern != "internal/agentmail/*" {
		t.Errorf("path = %q, want internal/agentmail/*", result.Granted[0].PathPattern)
	}
}

func TestReservePaths_Conflict(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"file_reservation_paths": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ReservationResult{
				Granted: nil,
				Conflicts: []ReservationConflict{
					{Path: "internal/agentmail/*", Holders: []string{"BlueLake"}},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ReservePaths(context.Background(), FileReservationOptions{
		ProjectKey: "/test",
		AgentName:  "TestAgent",
		Paths:      []string{"internal/agentmail/*"},
	})
	if err == nil {
		t.Fatal("expected conflict error, got nil")
	}
	if !IsReservationConflict(err) {
		t.Errorf("expected reservation conflict error, got: %v", err)
	}
	if result == nil {
		t.Fatal("expected result even with conflict")
	}
	if len(result.Conflicts) != 1 {
		t.Errorf("len(conflicts) = %d, want 1", len(result.Conflicts))
	}
}

func TestReleaseReservations(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"release_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"released": 2}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ReleaseReservations(context.Background(), "/test", "TestAgent", []string{"a/*"}, []int{1, 2})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.Released != 2 {
		t.Fatalf("released = %d, want 2", result.Released)
	}
}

func TestRenewReservations(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"renew_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return RenewReservationsResult{
				Renewed: 1,
				Reservations: []RenewedReservation{
					{ID: 1, PathPattern: "a/*"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RenewReservations(context.Background(), RenewReservationsOptions{
		ProjectKey:     "/test",
		AgentName:      "TestAgent",
		ExtendSeconds:  1800,
		ReservationIDs: []int{1},
		Paths:          []string{"a/*"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Renewed != 1 {
		t.Errorf("renewed = %d, want 1", result.Renewed)
	}
	if len(result.Reservations) != 1 {
		t.Fatalf("len(reservations) = %d, want 1", len(result.Reservations))
	}
	if result.Reservations[0].PathPattern != "a/*" {
		t.Errorf("path_pattern = %q, want %q", result.Reservations[0].PathPattern, "a/*")
	}
}

func TestStartSession(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"macro_start_session": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return SessionStartResult{
				Project: &Project{ID: 1, Slug: "ntm"},
				Agent:   &Agent{ID: 5, Name: "BlueLake"},
				Inbox:   []InboxMessage{},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.StartSession(context.Background(), "/test", "claude-code", "opus-4.5", "testing")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Project.Slug != "ntm" {
		t.Errorf("project slug = %q, want ntm", result.Project.Slug)
	}
	if result.Agent.Name != "BlueLake" {
		t.Errorf("agent name = %q, want BlueLake", result.Agent.Name)
	}
}

func TestPrepareThread(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"macro_prepare_thread": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return PrepareThreadResult{
				Agent: &Agent{ID: 5, Name: "BlueLake"},
				ThreadSummary: &ThreadSummary{
					ThreadID:    args["thread_id"].(string),
					KeyPoints:   []string{"point1"},
					ActionItems: []string{"item1"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	trueVal := true
	falseVal := false
	result, err := c.PrepareThread(context.Background(), PrepareThreadOptions{
		ProjectKey:         "/test",
		ThreadID:           "TKT-99",
		Program:            "claude-code",
		Model:              "opus-4.5",
		AgentName:          "BlueLake",
		TaskDescription:    "testing",
		LLMModel:           "opus-4.5",
		InboxLimit:         5,
		IncludeExamples:    &trueVal,
		IncludeInboxBodies: &falseVal,
		LLMMode:            &trueVal,
		RegisterIfMissing:  &trueVal,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ThreadSummary.ThreadID != "TKT-99" {
		t.Errorf("thread_id = %q, want TKT-99", result.ThreadSummary.ThreadID)
	}
}

func TestContactHandshake(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"macro_contact_handshake": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactHandshakeResult{
				Agent:         &Agent{ID: 5, Name: "BlueLake"},
				ContactStatus: "approved",
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ContactHandshake(context.Background(), ContactHandshakeOptions{
		ProjectKey:      "/test",
		AgentName:       "TestAgent",
		ToAgent:         "BlueLake",
		ToProject:       "/other",
		Reason:          "coordination",
		Program:         "claude-code",
		Model:           "opus-4.5",
		TaskDescription: "testing",
		AutoAccept:      true,
		WelcomeSubject:  "Hello!",
		WelcomeBody:     "Hi there",
		TTLSeconds:      7200,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.ContactStatus != "approved" {
		t.Errorf("status = %q, want approved", result.ContactStatus)
	}
}

func TestSendOverseerMessage(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/overseer/send") {
			// Handle MCP requests normally (not used here)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OverseerSendResult{
			Success:    true,
			MessageID:  300,
			Recipients: []string{"BlueLake"},
		})
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	result, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"BlueLake"},
		Subject:     "Urgent task",
		BodyMD:      "Please do this",
		ThreadID:    "thread-1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Success {
		t.Error("expected success=true")
	}
	if result.MessageID != 300 {
		t.Errorf("messageID = %d, want 300", result.MessageID)
	}
}

func TestSendOverseerMessage_Unauthorized(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"BlueLake"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsUnauthorized(err) {
		t.Errorf("expected unauthorized error, got: %v", err)
	}
}

func TestSendOverseerMessage_BadRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"detail": "invalid recipients"})
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid recipients") {
		t.Errorf("expected 'invalid recipients' in error, got: %v", err)
	}
}

func TestSendOverseerMessage_BadRequestNoDetail(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("not json"))
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"x"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "bad request") {
		t.Errorf("expected 'bad request' in error, got: %v", err)
	}
}

func TestSendOverseerMessage_ServerError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(context.Background(), OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"x"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestSendOverseerMessage_Timeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	c := NewClient(WithBaseURL(server.URL + "/mcp/"))
	_, err := c.SendOverseerMessage(ctx, OverseerMessageOptions{
		ProjectSlug: "ntm",
		Recipients:  []string{"x"},
		Subject:     "test",
		BodyMD:      "test",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestInstallPrecommitGuard(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"install_precommit_guard": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"installed": true}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	err := c.InstallPrecommitGuard(context.Background(), "/test", "/data/projects/ntm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestUninstallPrecommitGuard(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"uninstall_precommit_guard": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"uninstalled": true}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	err := c.UninstallPrecommitGuard(context.Background(), "/data/projects/ntm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGetMessage_NotImplemented(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.GetMessage(context.Background(), "/test", 42)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsNotImplemented(err) {
		t.Fatalf("expected not-implemented error, got %v", err)
	}
}

func TestSetContactPolicy(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"set_contact_policy": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ContactPolicyResult{
				AgentName: "BlueLake",
				Policy:    args["policy"].(string),
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.SetContactPolicy(context.Background(), "/test", "BlueLake", "open")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.AgentName != "BlueLake" {
		t.Fatalf("agent_name = %q, want BlueLake", result.AgentName)
	}
	if result.Policy != "open" {
		t.Fatalf("policy = %q, want open", result.Policy)
	}
}

func TestCheckConflicts(t *testing.T) {
	t.Parallel()

	mustFlexTime := func(value string) FlexTime {
		t.Helper()
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			t.Fatalf("parse time %q: %v", value, err)
		}
		return FlexTime{Time: parsed}
	}

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"list_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return []FileReservation{
				{
					ID:          1,
					PathPattern: "internal/**",
					AgentName:   "BlueLake",
					Exclusive:   true,
					CreatedTS:   mustFlexTime("2026-01-01T00:00:00Z"),
					ExpiresTS:   mustFlexTime("2099-01-01T00:00:00Z"),
				},
				{
					ID:          2,
					PathPattern: "internal/cli/*.go",
					AgentName:   "RedStone",
					Exclusive:   false,
					CreatedTS:   mustFlexTime("2026-01-01T00:00:00Z"),
					ExpiresTS:   mustFlexTime("2099-01-01T00:00:00Z"),
				},
				{
					ID:          3,
					PathPattern: "docs/**",
					AgentName:   "GreenLake",
					Exclusive:   false,
					CreatedTS:   mustFlexTime("2026-01-01T00:00:00Z"),
					ExpiresTS:   mustFlexTime("2099-01-01T00:00:00Z"),
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	conflicts, err := c.CheckConflicts(context.Background(), "/test", []string{"internal/cli/*.go", "docs/**"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("len(conflicts) = %d, want 1", len(conflicts))
	}
	if conflicts[0].Path != "internal/cli/*.go" {
		t.Errorf("path = %q, want internal/cli/*.go", conflicts[0].Path)
	}
	if got := strings.Join(conflicts[0].Holders, ","); got != "BlueLake,RedStone" {
		t.Errorf("holders = %q, want BlueLake,RedStone", got)
	}
}

func TestForceReleaseReservation(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"force_release_file_reservation": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return ForceReleaseResult{
				Success:        true,
				PreviousHolder: "BlueLake",
				PathPattern:    "a/*",
				Notified:       true,
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.ForceReleaseReservation(context.Background(), ForceReleaseOptions{
		ProjectKey:     "/test",
		AgentName:      "TestAgent",
		ReservationID:  1,
		Note:           "stale lock",
		NotifyPrevious: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Success {
		t.Error("expected success=true")
	}
	if result.PreviousHolder != "BlueLake" {
		t.Errorf("previous holder = %q, want BlueLake", result.PreviousHolder)
	}
}

func TestCallToolWithTimeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"test_tool": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{"ok": true}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.callToolWithTimeout(context.Background(), "test_tool", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(result), "true") {
		t.Errorf("unexpected result: %s", string(result))
	}
}

func TestRenewReservationsWithOptions_Alias(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"renew_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return RenewReservationsResult{Renewed: 1}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	result, err := c.RenewReservationsWithOptions(context.Background(), RenewReservationsOptions{
		ProjectKey:    "/test",
		AgentName:     "TestAgent",
		ExtendSeconds: 900,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Renewed != 1 {
		t.Errorf("renewed = %d, want 1", result.Renewed)
	}
}

func TestListAgents_Alias(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"resource:resource://agents/%2Ftest": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			return map[string]interface{}{
				"contents": []map[string]interface{}{
					{"text": `[{"id":1,"name":"BlueLake","program":"claude-code","model":"opus-4.5"}]`},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	agents, err := c.ListAgents(context.Background(), "/test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("len(agents) = %d, want 1", len(agents))
	}
	if agents[0].Name != "BlueLake" {
		t.Errorf("agent name = %q, want BlueLake", agents[0].Name)
	}
}

func TestRegisterAgent_WithOptionalFields(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"register_agent": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return Agent{ID: 1, Name: "TestAgent", Program: "ntm", Model: "opus"}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.RegisterAgent(context.Background(), RegisterAgentOptions{
		ProjectKey:      "/test",
		Program:         "claude-code",
		Model:           "opus-4.5",
		Name:            "TestAgent",
		TaskDescription: "testing",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify optional fields were passed
	if receivedArgs["name"] != "TestAgent" {
		t.Errorf("name = %v, want TestAgent", receivedArgs["name"])
	}
	if receivedArgs["task_description"] != "testing" {
		t.Errorf("task_description = %v, want testing", receivedArgs["task_description"])
	}
}

func TestFetchInbox_WithAllOptions(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return map[string]interface{}{
				"result": []InboxMessage{
					{ID: 1, Subject: "test", From: "BlueLake"},
				},
			}, nil
		},
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	sinceTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	msgs, err := c.FetchInbox(context.Background(), FetchInboxOptions{
		ProjectKey:    "/test",
		AgentName:     "TestAgent",
		UrgentOnly:    true,
		SinceTS:       &sinceTS,
		Limit:         5,
		IncludeBodies: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %d, want 1", len(msgs))
	}

	// Verify optional args were set
	if receivedArgs["urgent_only"] != true {
		t.Errorf("urgent_only = %v, want true", receivedArgs["urgent_only"])
	}
	if receivedArgs["include_bodies"] != true {
		t.Errorf("include_bodies = %v, want true", receivedArgs["include_bodies"])
	}
	if receivedArgs["limit"] == nil {
		t.Error("expected limit to be set")
	}
	if receivedArgs["since_ts"] == nil {
		t.Error("expected since_ts to be set")
	}
	if _, set := receivedArgs["announceable_only"]; set {
		t.Errorf("announceable_only = %v, want it left out when not asked for", receivedArgs["announceable_only"])
	}
}

// Loop 8, Behavior 24: AnnounceableOnly asks fetch_inbox for only the
// messages the turn-end check would announce now (untold and not snoozed
// inside the age cutoff, or returning from an ended snooze), and decodes each
// message's snoozed_until.
func TestFetchInbox_AnnounceableOnly(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(args map[string]interface{}) (interface{}, *JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			receivedArgs = args
			return map[string]interface{}{"result": []map[string]any{
				{"id": 3, "subject": "new", "from": "RedStone", "snoozed_until": "2030-01-02T03:04:05+00:00"},
			}}, nil
		},
	}))
	defer server.Close()

	msgs, err := NewClient(WithBaseURL(server.URL+"/")).FetchInbox(context.Background(), FetchInboxOptions{
		ProjectKey: "/test", AgentName: "BlueLake", AnnounceableOnly: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != 3 {
		t.Fatalf("msgs = %+v, want message 3", msgs)
	}
	if msgs[0].SnoozedUntil == nil || !msgs[0].SnoozedUntil.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("snoozed_until = %v, want 2030-01-02T03:04:05Z", msgs[0].SnoozedUntil)
	}
	if receivedArgs["announceable_only"] != true {
		t.Fatalf("announceable_only = %v, want true", receivedArgs["announceable_only"])
	}
	if _, set := receivedArgs["untold_only"]; set {
		t.Fatalf("untold_only = %v, want it never sent", receivedArgs["untold_only"])
	}
}

func TestCallTool_ServerDown(t *testing.T) {
	t.Parallel()

	c := NewClient(WithBaseURL("http://localhost:1/"))
	_, err := c.callTool(context.Background(), "test_tool", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsServerUnavailable(err) {
		t.Errorf("expected server unavailable error, got: %v", err)
	}
}

func TestCallTool_ContextTimeout(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.callTool(ctx, "test_tool", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !IsTimeout(err) {
		t.Errorf("expected timeout error, got: %v", err)
	}
}

func TestCallTool_Non200Status(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("error"))
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.callTool(context.Background(), "test_tool", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestCallTool_InvalidJSON(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("not json"))
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL + "/"))
	_, err := c.callTool(context.Background(), "test_tool", nil)
	if err == nil {
		t.Fatal("expected error for invalid JSON response")
	}
}

func TestCallTool_WithBearerToken(t *testing.T) {
	t.Parallel()

	var receivedAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		resp := JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      1,
			Result:  json.RawMessage(`{"ok":true}`),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	c := NewClient(WithBaseURL(server.URL+"/"), WithToken("my-secret"))
	_, err := c.callTool(context.Background(), "test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if receivedAuth != "Bearer my-secret" {
		t.Errorf("auth = %q, want 'Bearer my-secret'", receivedAuth)
	}
}

func TestReadResource_Errors(t *testing.T) {
	t.Parallel()

	t.Run("unauthorized", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(context.Background(), "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !IsUnauthorized(err) {
			t.Errorf("expected unauthorized, got: %v", err)
		}
	})

	t.Run("server_error", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("error"))
		}))
		defer server.Close()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(context.Background(), "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(ctx, "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !IsTimeout(err) {
			t.Errorf("expected timeout, got: %v", err)
		}
	})

	t.Run("json_rpc_error", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			resp := JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      1,
				Error:   &JSONRPCError{Code: -32000, Message: "resource unavailable"},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)
		}))
		defer server.Close()

		c := NewClient(WithBaseURL(server.URL + "/"))
		_, err := c.ReadResource(context.Background(), "resource://agents/test")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})
}

func TestNewClient_EnvVars(t *testing.T) {
	// Test env var fallback for base URL
	t.Setenv("AGENT_MAIL_URL", "http://envhost:9999/mcp/")
	t.Setenv("AGENT_MAIL_TOKEN", "env-token")

	c := NewClient()
	if c.baseURL != "http://envhost:9999/mcp/" {
		t.Errorf("baseURL = %q, want http://envhost:9999/mcp/", c.baseURL)
	}
	if c.bearerToken != "env-token" {
		t.Errorf("bearerToken = %q, want env-token", c.bearerToken)
	}
}

func TestNewClient_EnvURLNoTrailingSlash(t *testing.T) {
	t.Setenv("AGENT_MAIL_URL", "http://envhost:9999/mcp")
	t.Setenv("AGENT_MAIL_TOKEN", "")

	c := NewClient()
	if c.baseURL != "http://envhost:9999/mcp/" {
		t.Errorf("baseURL = %q, want http://envhost:9999/mcp/", c.baseURL)
	}
}

// importCall is one POST /reminders/import the fake server saw.
type importCall struct {
	Path, Auth string
	Records    []map[string]interface{}
}

// Loop 8, Behavior 6: ImportNotices sends 500 records per request with the
// bearer token, sums the counts, and numbers failures as the caller does.
func TestImportNotices_BatchesAndSums(t *testing.T) {
	var calls []importCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		var body struct {
			Records []map[string]interface{} `json:"records"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		calls = append(calls, importCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Records: body.Records})
		w.Header().Set("Content-Type", "application/json")
		switch len(calls) {
		case 1:
			_, _ = w.Write([]byte(`{"imported":500,"skipped":0,"failed":[]}`))
		case 2:
			_, _ = w.Write([]byte(`{"imported":498,"skipped":1,"failed":[{"index":3,"reason":"unknown_agent"}]}`))
		default:
			_, _ = w.Write([]byte(`{"imported":0,"skipped":200,"failed":[]}`))
		}
	}))
	defer srv.Close()

	toldAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	until := toldAt.Add(time.Hour)
	records := make([]NoticeImportRecord, 1200)
	for i := range records {
		records[i] = NoticeImportRecord{ProjectKey: "/p", AgentName: "BlueLake", MessageID: int64(i + 1)}
	}
	records[0].ToldAt, records[0].ToldBy = &toldAt, "ntm_stop_hook"
	records[1].SnoozedUntil = &until

	c := NewClient(WithBaseURL(srv.URL+"/mcp/"), WithToken("secret"))
	got, err := c.ImportNotices(context.Background(), records)
	if err != nil {
		t.Fatalf("ImportNotices: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("requests = %d, want 3", len(calls))
	}
	for i, want := range []int{500, 500, 200} {
		if calls[i].Path != "/reminders/import" || calls[i].Auth != "Bearer secret" || len(calls[i].Records) != want {
			t.Errorf("request %d: path %q, auth %q, %d records; want /reminders/import, Bearer secret, %d",
				i, calls[i].Path, calls[i].Auth, len(calls[i].Records), want)
		}
	}
	if first := calls[1].Records[0]["message_id"]; first != float64(501) {
		t.Errorf("second batch starts at message %v, want 501", first)
	}
	sent := calls[0].Records
	if sent[0]["told_at"] != "2026-11-30T12:00:00Z" || sent[0]["told_by"] != "ntm_stop_hook" || sent[0]["project_key"] != "/p" || sent[0]["agent_name"] != "BlueLake" {
		t.Errorf("first record = %v", sent[0])
	}
	if _, has := sent[0]["snoozed_until"]; has {
		t.Errorf("record without a snooze sends snoozed_until: %v", sent[0])
	}
	for _, key := range []string{"told_at", "told_by"} {
		if _, has := sent[1][key]; has {
			t.Errorf("record without a told time sends %s: %v", key, sent[1])
		}
	}
	if sent[1]["snoozed_until"] != "2026-11-30T13:00:00Z" {
		t.Errorf("second record = %v", sent[1])
	}
	if got.Imported != 998 || got.Skipped != 201 || len(got.Failed) != 1 ||
		got.Failed[0] != (NoticeImportFailure{Index: 503, Reason: "unknown_agent"}) {
		t.Errorf("result = %+v, want 998 imported, 201 skipped, failure at 503", got)
	}
}

func TestImportNotices_Empty(t *testing.T) {
	c := NewClient(WithBaseURL("http://127.0.0.1:1/mcp/"))
	got, err := c.ImportNotices(context.Background(), nil)
	if err != nil || got.Imported != 0 || got.Skipped != 0 || got.Failed == nil || len(got.Failed) != 0 {
		t.Fatalf("ImportNotices(nil) = %+v, %v; want zero counts, an empty failure list and no request", got, err)
	}
}

func TestImportNotices_Errors(t *testing.T) {
	records := []NoticeImportRecord{{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 1}}
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"wrong token", http.StatusUnauthorized, ErrUnauthorized},
		{"server error", http.StatusInternalServerError, ErrServerUnavailable},
		{"bad gateway", http.StatusBadGateway, ErrServerUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			_, err := NewClient(WithBaseURL(srv.URL+"/mcp/")).ImportNotices(context.Background(), records)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Operation != "reminders/import" || apiErr.StatusCode != tc.status {
				t.Fatalf("error = %#v, want an APIError for reminders/import with HTTP %d", err, tc.status)
			}
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		_, err := NewClient(WithBaseURL("http://127.0.0.1:1/mcp/")).ImportNotices(context.Background(), records)
		if !errors.Is(err, ErrServerUnavailable) {
			t.Fatalf("error = %v, want ErrServerUnavailable", err)
		}
	})
}

// restCall is one REST request a fake Agent Mail saw: its path, bearer
// header and JSON body.
type restCall struct {
	Path, Auth string
	Body       map[string]interface{}
}

// restFake answers every POST with answer and records it.
func restFake(t *testing.T, answer string) (*httptest.Server, *[]restCall) {
	t.Helper()
	var calls []restCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		calls = append(calls, restCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// Loop 8, Behavior 12: TurnEndCheck posts the turn-end request with the
// bearer token and decodes a reminder answer, ids and told time included.
func TestTurnEndCheck_RequestAndReminder(t *testing.T) {
	srv, calls := restFake(t, `{"status":"reminder","agent_name":"BlueLake","reminder":"You have 2 new messages.","message_ids":[7,9],`+
		`"messages":[{"id":7,"sender":"RedStone","subject":"plan <draft>\nv2"},{"id":9,"sender":"GreenCastle","subject":""}],`+
		`"told_at":"2026-12-01T10:00:00.123456Z","settings":{"NO_NAME_NOTICE_RATE":0.1}}`)
	c := NewClient(WithBaseURL(srv.URL+"/mcp/"), WithToken("secret"))
	got, err := c.TurnEndCheck(context.Background(), TurnEndCheckRequest{
		ProjectKey: "/p", Tool: "codex", SessionID: "s-1", FallbackAgentName: "BlueLake", ToldBy: ToldByNtmStopHook,
	})
	if err != nil {
		t.Fatalf("TurnEndCheck: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("requests = %d, want 1", len(*calls))
	}
	call := (*calls)[0]
	want := map[string]interface{}{"project_key": "/p", "tool": "codex", "session_id": "s-1", "fallback_agent_name": "BlueLake", "told_by": "ntm_stop_hook"}
	if call.Path != "/reminders/turn-end" || call.Auth != "Bearer secret" || len(call.Body) != len(want) {
		t.Fatalf("request = %+v, want /reminders/turn-end, Bearer secret, body %v", call, want)
	}
	for key, value := range want {
		if call.Body[key] != value {
			t.Errorf("body[%s] = %v, want %v", key, call.Body[key], value)
		}
	}
	toldAt := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	if got.Status != TurnEndStatusReminder || got.AgentName != "BlueLake" || got.Reminder != "You have 2 new messages." ||
		len(got.MessageIDs) != 2 || got.MessageIDs[0] != 7 || got.MessageIDs[1] != 9 ||
		got.ToldAt == nil || !got.ToldAt.Equal(toldAt) || got.Settings["NO_NAME_NOTICE_RATE"] != 0.1 {
		t.Fatalf("result = %+v", got)
	}
	wantMessages := []TurnEndMessage{{ID: 7, Sender: "RedStone", Subject: "plan <draft>\nv2"}, {ID: 9, Sender: "GreenCastle"}}
	if len(got.Messages) != len(wantMessages) {
		t.Fatalf("messages = %+v, want %+v", got.Messages, wantMessages)
	}
	for i := range wantMessages {
		if got.Messages[i] != wantMessages[i] {
			t.Fatalf("message %d = %+v, want %+v (subject raw)", i, got.Messages[i], wantMessages[i])
		}
	}
}

// Loop 8, Behavior 12: optional fields are left out when empty, and the
// other statuses decode with no ids or time.
func TestTurnEndCheck_OptionalFieldsAndOtherStatuses(t *testing.T) {
	for _, tc := range []struct {
		answer, status, notice string
	}{
		{`{"status":"nothing_new","agent_name":"BlueLake","settings":{}}`, TurnEndStatusNothingNew, ""},
		{`{"status":"disabled","settings":{}}`, TurnEndStatusDisabled, ""},
		{`{"status":"no_agent","notice":"Name yourself","settings":{}}`, TurnEndStatusNoAgent, "Name yourself"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			srv, calls := restFake(t, tc.answer)
			got, err := NewClient(WithBaseURL(srv.URL+"/mcp/")).TurnEndCheck(context.Background(), TurnEndCheckRequest{
				ProjectKey: "/p", Tool: "claude", ToldBy: ToldByNtmIdleNudge,
			})
			if err != nil {
				t.Fatalf("TurnEndCheck: %v", err)
			}
			body := (*calls)[0].Body
			if body["told_by"] != "ntm_idle_nudge" || body["tool"] != "claude" {
				t.Fatalf("request = %+v", (*calls)[0])
			}
			for _, key := range []string{"session_id", "fallback_agent_name"} {
				if _, has := body[key]; has {
					t.Errorf("empty %s was sent: %v", key, body)
				}
			}
			if got.Status != tc.status || got.Notice != tc.notice || got.MessageIDs != nil || got.ToldAt != nil {
				t.Fatalf("result = %+v", got)
			}
		})
	}
}

// Loop 8, Behavior 12: ReleaseNotices posts the release request with the
// bearer token and returns how many notices Agent Mail released.
func TestReleaseNotices_Request(t *testing.T) {
	srv, calls := restFake(t, `{"released":2}`)
	toldAt := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	got, err := NewClient(WithBaseURL(srv.URL+"/mcp/"), WithToken("secret")).ReleaseNotices(context.Background(), ReleaseNoticesRequest{
		ProjectKey: "/p", AgentName: "BlueLake", ToldBy: ToldByNtmIdleNudge, ToldAt: toldAt, MessageIDs: []int64{7, 9},
	})
	if err != nil {
		t.Fatalf("ReleaseNotices: %v", err)
	}
	call := (*calls)[0]
	if call.Path != "/reminders/release" || call.Auth != "Bearer secret" || len(call.Body) != 5 ||
		call.Body["project_key"] != "/p" || call.Body["agent_name"] != "BlueLake" || call.Body["told_by"] != "ntm_idle_nudge" ||
		call.Body["told_at"] != "2026-12-01T10:00:00.123456Z" {
		t.Fatalf("request = %+v", call)
	}
	if ids, _ := call.Body["message_ids"].([]interface{}); len(ids) != 2 || ids[0] != float64(7) || ids[1] != float64(9) {
		t.Fatalf("message_ids = %v", call.Body["message_ids"])
	}
	if got.Released != 2 {
		t.Fatalf("result = %+v, want 2 released", got)
	}
}

// Loop 8, Behavior 12: both calls map a server that is down or answers 5xx
// to ErrServerUnavailable, a passed deadline to ErrTimeout, and 401 to
// ErrUnauthorized.
func TestTurnEndCheckAndReleaseNotices_Errors(t *testing.T) {
	calls := map[string]func(c *Client, ctx context.Context) error{
		"reminders/turn-end": func(c *Client, ctx context.Context) error {
			_, err := c.TurnEndCheck(ctx, TurnEndCheckRequest{ProjectKey: "/p", Tool: "claude", ToldBy: ToldByNtmStopHook})
			return err
		},
		"reminders/release": func(c *Client, ctx context.Context) error {
			_, err := c.ReleaseNotices(ctx, ReleaseNoticesRequest{ProjectKey: "/p", AgentName: "BlueLake", ToldBy: ToldByNtmIdleNudge, ToldAt: time.Now(), MessageIDs: []int64{1}})
			return err
		},
	}
	for op, call := range calls {
		t.Run(op, func(t *testing.T) {
			for _, tc := range []struct {
				status int
				want   error
			}{
				{http.StatusInternalServerError, ErrServerUnavailable},
				{http.StatusBadGateway, ErrServerUnavailable},
				{http.StatusUnauthorized, ErrUnauthorized},
			} {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
				}))
				err := call(NewClient(WithBaseURL(srv.URL+"/mcp/")), context.Background())
				srv.Close()
				var apiErr *APIError
				if !errors.Is(err, tc.want) || !errors.As(err, &apiErr) || apiErr.Operation != op || apiErr.StatusCode != tc.status {
					t.Fatalf("HTTP %d: error = %#v, want %v from %s", tc.status, err, tc.want, op)
				}
			}

			if err := call(NewClient(WithBaseURL("http://127.0.0.1:1/mcp/")), context.Background()); !errors.Is(err, ErrServerUnavailable) {
				t.Fatalf("connection refused: error = %v, want ErrServerUnavailable", err)
			}

			release := make(chan struct{})
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			defer slow.Close()
			defer close(release)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if err := call(NewClient(WithBaseURL(slow.URL+"/mcp/")), ctx); !errors.Is(err, ErrTimeout) {
				t.Fatalf("deadline: error = %v, want ErrTimeout", err)
			}
		})
	}
}

// snoozeToolServer answers snooze_message the way Agent Mail's MCP endpoint
// does: an MCP tool result envelope holding the saved time, or, when
// errText is set, an isError envelope with Agent Mail's error text. It
// records the arguments of every call.
func snoozeToolServer(t *testing.T, errText string, calls *[]map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		params, _ := req.Params.(map[string]any)
		if name, _ := params["name"].(string); name != "snooze_message" {
			t.Errorf("tool = %q, want snooze_message", name)
		}
		args, _ := params["arguments"].(map[string]any)
		*calls = append(*calls, args)
		result := map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": errText}}}
		if errText == "" {
			saved := map[string]any{"message_id": args["message_id"], "snoozed_until": "2030-01-02T03:04:05+00:00"}
			text, _ := json.Marshal(saved)
			result = map[string]any{"isError": false, "structuredContent": saved, "content": []map[string]any{{"type": "text", "text": string(text)}}}
		}
		raw, _ := json.Marshal(result)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
	}))
}

// Loop 8, Behavior 19: SnoozeMessage calls snooze_message with the project,
// agent, message id, the time as RFC3339 UTC and the agent's registration
// token, and returns the time Agent Mail saved.
func TestSnoozeMessage_SavesThroughTool(t *testing.T) {
	t.Parallel()
	var calls []map[string]any
	server := snoozeToolServer(t, "", &calls)
	defer server.Close()
	c := NewClient(WithBaseURL(server.URL + "/"))
	c.SetRegistrationToken("/proj", "BlueLake", "tok-blue")

	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.FixedZone("EST", -5*3600))
	saved, err := c.SnoozeMessage(context.Background(), "/proj", "BlueLake", 42, until)
	if err != nil {
		t.Fatalf("SnoozeMessage: %v", err)
	}
	if want := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC); !saved.Equal(want) {
		t.Fatalf("saved = %v, want Agent Mail's time %v", saved, want)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	args := calls[0]
	if args["project_key"] != "/proj" || args["agent_name"] != "BlueLake" || args["message_id"] != float64(42) ||
		args["until"] != "2030-01-02T08:04:05Z" || args["registration_token"] != "tok-blue" {
		t.Fatalf("snooze_message args = %v", args)
	}
}

// Loop 8, Behaviors 19, 21 and 22: an Agent Mail tool error comes back as an
// APIError for snooze_message whose text is Agent Mail's, as its MCP endpoint
// sends it.
func TestSnoozeMessage_ToolErrorKeepsAgentMailText(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"Error calling tool 'snooze_message': until must be a future ISO-8601 time",
		"Error calling tool 'snooze_message': message 42 is not addressed to BlueLake",
		"INVALID_ARGUMENT: until must be a future ISO-8601 time",
	} {
		var calls []map[string]any
		server := snoozeToolServer(t, text, &calls)
		_, err := NewClient(WithBaseURL(server.URL+"/")).SnoozeMessage(context.Background(), "/proj", "BlueLake", 42, time.Now().Add(time.Hour))
		server.Close()
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Operation != "snooze_message" {
			t.Fatalf("error = %#v, want an APIError for snooze_message", err)
		}
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("error = %q, want it to hold Agent Mail's text %q", err, text)
		}
	}
}

// TestCreateAgentIdentityAllowsASlowSave pins the time one create call may
// take. The server took up to about 5.5s to save an identity on 2026-12-30.
// The limit must also end before the HTTP client's own timeout, so that a slow
// server is reported as ErrTimeout rather than ErrServerUnavailable.
func TestCreateAgentIdentityAllowsASlowSave(t *testing.T) {
	t.Parallel()

	var budget time.Duration
	transport := deadlineRecorder(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok {
			t.Error("create request has no deadline")
		}
		budget = time.Until(deadline)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"id":7,"name":"BlueLake"}}`)),
		}, nil
	})

	c := NewClient(WithHTTPClient(&http.Client{Transport: transport, Timeout: DefaultTimeout}))
	if _, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
		ProjectKey: "/test",
		Program:    "claude-code",
		Model:      "opus",
	}); err != nil {
		t.Fatalf("CreateAgentIdentity: %v", err)
	}
	if budget < 8*time.Second || budget > DefaultTimeout-500*time.Millisecond {
		t.Fatalf("create request budget = %v, want between 8s and %v", budget, DefaultTimeout-500*time.Millisecond)
	}
}

type deadlineRecorder func(*http.Request) (*http.Response, error)

func (f deadlineRecorder) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
