// Package decide is Waypoint's pluggable decision-model layer: typed
// questions about a state (yes/no, a choice, a score) answered with
// probabilities by whichever backend is set up, free or paid. It is a leaf:
// it imports only the standard library, so core and every domain can use it
// without a cycle (WP-ADR151).
package decide

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// QuestionType is what a question asks for.
type QuestionType string

const (
	// TypeNoul is a yes/no question; the answer's Noul is P(yes).
	TypeNoul QuestionType = "noul"
	// TypeChoice picks one of Criteria; the answer has a Probabilities entry for each.
	TypeChoice QuestionType = "choice"
	// TypeScore places the state on Scale; the answer's Score is the expected value.
	TypeScore QuestionType = "score"
)

// ScalePoint is one step of a score scale.
type ScalePoint struct {
	Name  string  `json:"name"`
	Score float64 `json:"score"`
	Means string  `json:"means"`
}

// Question is one typed question.
type Question struct {
	Type         QuestionType `json:"type"`
	Instructions string       `json:"instructions,omitempty"`
	// Criteria names each answer of a choice, and what it means (nil: no gloss).
	Criteria map[string]*string `json:"criteria,omitempty"`
	// Scale is a score question's steps, each named in the answer's Probabilities.
	Scale []ScalePoint `json:"scale,omitempty"`
}

// Answer is a decision model's answer to one question.
type Answer struct {
	Type string `json:"type"`
	// Noul is P(yes) of a noul question.
	Noul float64 `json:"noul"`
	// Score is a score question's expected value over its scale.
	Score      float64 `json:"score"`
	Confidence float64 `json:"confidence"`
	// Choice is the most likely choice of a choice question.
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	// Inverted: the backend answered "no" with P(no) > 0.5, and Noul was
	// recomputed as 1 - P(no) (see the answer guard in systemone.go).
	Inverted bool `json:"inverted,omitempty"`
	// Uncertain: the backend explicitly answered "unsure" rather than yes/no.
	Uncertain bool `json:"uncertain,omitempty"`
}

// Request asks Questions about State.
type Request struct {
	Model     string
	State     string
	Questions map[string]Question
}

// Response is a Decider's answers, with what they cost.
type Response struct {
	Model      string
	Backend    string
	Paid       bool
	Answers    map[string]Answer
	TokensIn   int64
	TokensOut  int64
	DurationMS int64
	// Chunks is how many requests the questions took.
	Chunks int
}

// Decider answers typed questions about a state.
type Decider interface {
	Name() string
	// Paid is whether a call costs money; a chain skips a paid one unless allowed.
	Paid() bool
	Decide(ctx context.Context, req Request) (*Response, error)
}

var (
	// ErrNoDecider: no decision backend is set up or allowed.
	ErrNoDecider = errors.New("no decision model")
	// ErrInvalidProbability: an answer carried a number that isn't a probability.
	ErrInvalidProbability = errors.New("decision model gave an invalid probability")
	// ErrEndpointBlocked: an endpoint URL points somewhere a model must not be called.
	ErrEndpointBlocked = errors.New("decision endpoint is blocked")
)

const probEps = 1e-9

func validProb(p float64) bool {
	return !math.IsNaN(p) && !math.IsInf(p, 0) && p >= -probEps && p <= 1+probEps
}

// CheckProbabilities refuses answers whose probabilities aren't probabilities.
// Every caller weighs by them (an expected score, a mean over several asks,
// a threshold), so one out of range moves a decision by more than any answer
// could: a 5 where 0.5 was meant outvotes eight other asks. The ask failed,
// as any other malformed reply; nothing is clamped into a number the model
// didn't give. A choice's or score's distribution must also add up to about 1.
func CheckProbabilities(answers map[string]Answer) error {
	for q, a := range answers {
		if !validProb(a.Noul) || !validProb(a.Confidence) {
			return fmt.Errorf("%w: %q has noul %v, confidence %v", ErrInvalidProbability, q, a.Noul, a.Confidence)
		}
		sum := 0.0
		for k, p := range a.Probabilities {
			if !validProb(p) {
				return fmt.Errorf("%w: %q answer %q is %v", ErrInvalidProbability, q, k, p)
			}
			sum += p
		}
		if len(a.Probabilities) > 0 && (a.Type == string(TypeChoice) || a.Type == string(TypeScore)) && (sum < 0.95 || sum > 1.05) {
			return fmt.Errorf("%w: %q probabilities add up to %v", ErrInvalidProbability, q, sum)
		}
	}
	return nil
}
