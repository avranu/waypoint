package decide

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The inversion guard's tolerances: a backend that says "no" with more than
// this much P(no), or "yes" with less than this much P(yes), is read by its
// stated answer, not by a Noul field that might be P(answer) instead of P(yes).
const (
	inversionMin = 0.505
	yesFloor     = 0.495
)

// maxReply bounds what is read of a reply.
const maxReply = 8 << 20

// httpDecider is the chunked, typed-question client the System One and
// Decisions v1 adapters share; they differ in path and defaults.
type httpDecider struct {
	name         string
	endpoint     *url.URL
	client       *http.Client
	defaultModel string
	paid         bool
	flatten      bool
	maxPerChunk  int
}

func newHTTPDecider(name, baseURL, path, apiKey, model string, paid, flatten, allowLoopback bool, maxPerChunk int, timeout time.Duration, base *http.Client) (*httpDecider, error) {
	u, err := ValidateEndpointURL(baseURL, allowLoopback)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("decision endpoint has no path")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	ep := *u
	ep.Path = strings.TrimRight(u.Path, "/") + path
	ep.RawPath = ""
	ep.RawQuery, ep.Fragment = "", ""
	client, err := NewSafeHTTPClient(base, &ep, apiKey, allowLoopback, timeout)
	if err != nil {
		return nil, err
	}
	return &httpDecider{
		name: name, endpoint: &ep, defaultModel: model, paid: paid, flatten: flatten, maxPerChunk: maxPerChunk,
		client: client,
	}, nil
}

func (d *httpDecider) Name() string { return d.name }
func (d *httpDecider) Paid() bool   { return d.paid }

type wireScale struct {
	Name  string  `json:"name"`
	Score float64 `json:"score"`
	Means string  `json:"means"`
}

type wireQuestion struct {
	Type         QuestionType `json:"type"`
	Instructions string       `json:"instructions,omitempty"`
	Criteria     any          `json:"criteria,omitempty"`
	Scale        []wireScale  `json:"scale,omitempty"`
}

type wireAnswer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul"`
	Score         *float64           `json:"score"`
	Choice        string             `json:"choice"`
	Confidence    float64            `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
	// Answer and Probability are the stated answer ("yes", "no") and P(it).
	Answer      string   `json:"answer"`
	Probability *float64 `json:"probability"`
}

type wireReply struct {
	Model   string                `json:"model"`
	Answers map[string]wireAnswer `json:"answers"`
	Usage   struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		InputTokens      int64 `json:"input_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		OutputTokens     int64 `json:"output_tokens"`
	} `json:"usage"`
}

func (d *httpDecider) encode(qs map[string]Question) (map[string]wireQuestion, error) {
	out := make(map[string]wireQuestion, len(qs))
	for k, q := range qs {
		w := wireQuestion{Type: q.Type, Instructions: q.Instructions}
		switch q.Type {
		case TypeNoul:
		case TypeChoice:
			if len(q.Criteria) == 0 {
				return nil, fmt.Errorf("choice question %q has no criteria", k)
			}
			w.Criteria = d.criteria(q.Criteria)
		case TypeScore:
			if len(q.Scale) == 0 {
				return nil, fmt.Errorf("score question %q has no scale", k)
			}
			for _, p := range q.Scale {
				w.Scale = append(w.Scale, wireScale(p))
			}
			if len(q.Criteria) > 0 {
				w.Criteria = d.criteria(q.Criteria)
			}
		default:
			return nil, fmt.Errorf("question %q has unknown type %q", k, q.Type)
		}
		out[k] = w
	}
	return out, nil
}

// criteria is the criteria as sent: gloss-less ones are "" when flattened
// (Ollama's schema takes only strings), null otherwise.
func (d *httpDecider) criteria(c map[string]*string) any {
	if !d.flatten {
		return c
	}
	flat := make(map[string]string, len(c))
	for k, v := range c {
		flat[k] = ""
		if v != nil {
			flat[k] = *v
		}
	}
	return flat
}

// Decide asks req's questions in chunks.
func (d *httpDecider) Decide(ctx context.Context, req Request) (*Response, error) {
	model := req.Model
	if model == "" {
		model = d.defaultModel
	}
	resp := &Response{Model: model, Backend: d.name, Paid: d.paid, Answers: make(map[string]Answer, len(req.Questions))}
	start := time.Now()
	for _, chunk := range ChunkQuestions(req.Questions, d.maxPerChunk, nil) {
		reply, err := d.call(ctx, model, req.State, chunk)
		if err != nil {
			return nil, err
		}
		if resp.Chunks == 0 && reply.Model != "" {
			resp.Model = reply.Model
		}
		resp.Chunks++
		resp.TokensIn += max(int64(0), reply.Usage.PromptTokens, reply.Usage.InputTokens)
		resp.TokensOut += max(int64(0), reply.Usage.CompletionTokens, reply.Usage.OutputTokens)
		for k, q := range chunk {
			wa, ok := reply.Answers[k]
			if !ok {
				return nil, fmt.Errorf("the decision model left %q unanswered", k)
			}
			a, err := parseAnswer(k, q, wa)
			if err != nil {
				return nil, err
			}
			resp.Answers[k] = a
		}
	}
	if err := CheckProbabilities(resp.Answers); err != nil {
		return nil, err
	}
	resp.DurationMS = time.Since(start).Milliseconds()
	return resp, nil
}

func (d *httpDecider) call(ctx context.Context, model, state string, chunk map[string]Question) (*wireReply, error) {
	qs, err := d.encode(chunk)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"model": model, "state": state, "questions": qs})
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, d.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Accept", "application/json")
	res, err := d.client.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d.name, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxReply+1))
	if err != nil {
		return nil, fmt.Errorf("%s: reading reply: %w", d.name, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("%s: status %d: %s", d.name, res.StatusCode, snippet(raw))
	}
	if len(raw) > maxReply {
		return nil, fmt.Errorf("%s: response too large (exceeds %d bytes)", d.name, maxReply)
	}
	var reply wireReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("%s: undecodable reply: %w", d.name, err)
	}
	return &reply, nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= 300 {
		return s
	}
	n := 0
	for i := range s {
		if n == 300 {
			return s[:i]
		}
		n++
	}
	return s
}

// parseAnswer reads one answer to q, and refuses one that can't be read.
func parseAnswer(key string, q Question, w wireAnswer) (Answer, error) {
	if w.Type != "" && w.Type != string(q.Type) {
		return Answer{}, fmt.Errorf("the decision model answered %q as %q, asked as %q", key, w.Type, q.Type)
	}
	a := Answer{Type: string(q.Type), Confidence: w.Confidence, Probabilities: w.Probabilities}
	switch q.Type {
	case TypeNoul:
		p, inverted, err := noulOf(key, w)
		if err != nil {
			return Answer{}, err
		}
		a.Noul, a.Inverted = p, inverted
		if a.Confidence == 0 {
			a.Confidence = math.Max(a.Noul, 1-a.Noul)
		}
	case TypeChoice:
		for name := range w.Probabilities {
			if _, ok := q.Criteria[name]; !ok {
				return Answer{}, fmt.Errorf("the decision model gave %q probability for %q, not one of its criteria", key, name)
			}
		}
		a.Choice = w.Choice
		if a.Choice == "" {
			a.Choice = argmax(w.Probabilities)
		}
		if a.Choice == "" {
			return Answer{}, fmt.Errorf("the decision model gave %q no choice", key)
		}
		if _, ok := q.Criteria[a.Choice]; !ok {
			return Answer{}, fmt.Errorf("the decision model answered %q with %q, not one of its criteria", key, a.Choice)
		}
		if a.Confidence == 0 {
			a.Confidence = w.Probabilities[a.Choice]
		}
	case TypeScore:
		switch {
		case len(w.Probabilities) > 0:
			s, err := expectedScore(key, q.Scale, w.Probabilities)
			if err != nil {
				return Answer{}, err
			}
			a.Score = s
			if a.Confidence == 0 {
				a.Confidence = w.Probabilities[argmax(w.Probabilities)]
			}
		case w.Score != nil && !math.IsNaN(*w.Score) && !math.IsInf(*w.Score, 0):
			lo, hi := scaleRange(q.Scale)
			if *w.Score < lo || *w.Score > hi {
				return Answer{}, fmt.Errorf("the decision model scored %q %v, outside its scale %v to %v", key, *w.Score, lo, hi)
			}
			a.Score = *w.Score
		default:
			return Answer{}, fmt.Errorf("the decision model gave %q no score", key)
		}
	}
	return a, nil
}

// noulOf is P(yes) from an answer, guarded against a backend whose Noul is
// the probability of its stated answer rather than of yes: "no" with
// P(no)=0.9 has a P(yes) of 0.1, whatever Noul says.
func noulOf(key string, w wireAnswer) (p float64, inverted bool, err error) {
	if w.Probability != nil && !validProb(*w.Probability) {
		return 0, false, fmt.Errorf("%w: %q probability %v", ErrInvalidProbability, key, *w.Probability)
	}
	if w.Noul != nil && !validProb(*w.Noul) {
		return 0, false, fmt.Errorf("%w: %q noul %v", ErrInvalidProbability, key, *w.Noul)
	}
	switch strings.ToLower(strings.TrimSpace(w.Answer)) {
	case "no":
		if w.Probability != nil {
			prob := *w.Probability
			if prob < yesFloor {
				return 0, false, fmt.Errorf("the decision model answered %q no with a probability of %v", key, prob)
			}
			if w.Noul == nil {
				return 1 - prob, prob > inversionMin, nil
			}
			n := *w.Noul
			if math.Abs(n-(1-prob)) <= 0.01+probEps {
				return n, false, nil
			}
			if prob > inversionMin && math.Abs(n-prob) <= 0.01+probEps {
				return 1 - prob, true, nil
			}
			return 0, false, fmt.Errorf("the decision model answered %q no with probability %v and contradictory noul %v", key, prob, n)
		}
		if w.Noul != nil && *w.Noul > inversionMin {
			return 0, false, fmt.Errorf("the decision model answered %q no with contradictory noul %v", key, *w.Noul)
		}
	case "yes":
		if w.Probability != nil {
			prob := *w.Probability
			if prob < yesFloor {
				return 0, false, fmt.Errorf("the decision model answered %q yes with a probability of %v", key, prob)
			}
			if w.Noul == nil {
				return prob, false, nil
			}
			if prob >= inversionMin && *w.Noul < yesFloor {
				return 0, false, fmt.Errorf("the decision model answered %q yes with probability %v and contradictory noul %v", key, prob, *w.Noul)
			}
		}
		if w.Noul != nil && *w.Noul < yesFloor {
			return 0, false, fmt.Errorf("the decision model answered %q yes with contradictory noul %v", key, *w.Noul)
		}
	case "":
	default:
		return 0, false, fmt.Errorf("the decision model answered %q with %q, not yes or no", key, w.Answer)
	}
	if w.Noul == nil {
		return 0, false, fmt.Errorf("the decision model gave %q no probability", key)
	}
	return *w.Noul, false, nil
}

func scaleRange(scale []ScalePoint) (lo, hi float64) {
	lo, hi = math.Inf(1), math.Inf(-1)
	for _, p := range scale {
		lo, hi = min(lo, p.Score), max(hi, p.Score)
	}
	return lo, hi
}

// expectedScore is the mean of the scale's scores weighted by probs, which
// name scale points.
func expectedScore(key string, scale []ScalePoint, probs map[string]float64) (float64, error) {
	score := make(map[string]float64, len(scale))
	for _, s := range scale {
		score[s.Name] = s.Score
	}
	var sum, weighted float64
	for name, p := range probs {
		s, ok := score[name]
		if !ok {
			return 0, fmt.Errorf("the decision model scored %q with %q, not on its scale", key, name)
		}
		if !validProb(p) {
			return 0, fmt.Errorf("%w: %q score %q is %v", ErrInvalidProbability, key, name, p)
		}
		sum += p
		weighted += p * s
	}
	if sum <= 0 {
		return 0, fmt.Errorf("the decision model gave %q no weight on its scale", key)
	}
	return weighted / sum, nil
}

// argmax is the likeliest key of p (the first by name on a tie), or "".
func argmax(p map[string]float64) string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	best := ""
	for _, k := range keys {
		if best == "" || p[k] > p[best] {
			best = k
		}
	}
	return best
}
