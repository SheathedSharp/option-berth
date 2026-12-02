package model

// The decisions wire schema asks a score question for an array of
// {"score": <number>, "description": "<text>"} objects. An object map keyed by
// "0"/"1" is the shape every provider rejects with HTTP 400 (expected array,
// received object), so both requests this package sends are pinned here.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

const scoreAnswersJSON = `{"model":"jev-test","answers":{"task_relevant":{"type":"noul","noul":0.9},"needs_human":{"type":"noul","noul":0.2},"urgency":{"type":"score","score":0.66},"next_option":{"type":"choice","choice":"restart_service","probabilities":{"inspect_logs":0.1,"restart_service":0.8,"continue_without_action":0.1},"confidence":0.8}}}`

// assertUrgencyCriteriaArray decodes the raw decisions request body and fails
// unless questions.urgency.criteria is exactly a two-element array of
// {score, description} objects ordered from 0 to 1.
func assertUrgencyCriteriaArray(t *testing.T, raw []byte) {
	t.Helper()
	var body struct {
		Questions map[string]struct {
			Type     string          `json:"type"`
			Criteria json.RawMessage `json:"criteria"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	urgency, ok := body.Questions["urgency"]
	if !ok {
		t.Fatalf("request has no urgency question: %s", raw)
	}
	if urgency.Type != "score" {
		t.Fatalf("urgency type = %q, want score", urgency.Type)
	}
	var criteria []struct {
		Score       *float64 `json:"score"`
		Description *string  `json:"description"`
	}
	if err := json.Unmarshal(urgency.Criteria, &criteria); err != nil {
		t.Fatalf("urgency criteria is not a JSON array of score objects: %v (%s)", err, urgency.Criteria)
	}
	if len(criteria) != 2 {
		t.Fatalf("urgency criteria = %s, want two points", urgency.Criteria)
	}
	for i, want := range []float64{0, 1} {
		if criteria[i].Score == nil || *criteria[i].Score != want {
			t.Fatalf("criteria[%d].score = %v, want %v (%s)", i, criteria[i].Score, want, urgency.Criteria)
		}
		if criteria[i].Description == nil || *criteria[i].Description == "" {
			t.Fatalf("criteria[%d].description is empty (%s)", i, urgency.Criteria)
		}
	}
	if urgency.Criteria[0] != '[' {
		t.Fatalf("urgency criteria starts with %q, want an array", urgency.Criteria[0])
	}
}

func collectDecisionsRequest(t *testing.T, respond string, call func(Client) error) []byte {
	t.Helper()
	var seen []byte
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := readAllBody(r)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		seen = raw
		_, _ = w.Write([]byte(respond))
	}))
	defer server.Close()
	if err := call(Client{Endpoint: server.URL, Model: "jev-test", APIKey: "k", HTTPClient: server.Client()}); err != nil {
		t.Fatalf("assess: %v", err)
	}
	if seen == nil {
		t.Fatal("no request reached the endpoint")
	}
	return seen
}

func readAllBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func TestEvaluateSendsScoreCriteriaAsArray(t *testing.T) {
	raw := collectDecisionsRequest(t, scoreAnswersJSON, func(c Client) error {
		_, err := c.Evaluate(context.Background(), protocolArtifact(t), protocolTask())
		return err
	})
	assertUrgencyCriteriaArray(t, raw)
}

func TestEvaluateWorldSendsScoreCriteriaAsArray(t *testing.T) {
	raw := collectDecisionsRequest(t, scoreAnswersJSON, func(c Client) error {
		_, err := c.EvaluateWorld(context.Background(), triageWorld(), TaskContext{
			Task: "Fix the API", AuthorizedOptions: []string{"inspect_logs", "restart_service", "continue_without_action"},
		})
		return err
	})
	assertUrgencyCriteriaArray(t, raw)
}
