package pipeline

import "strings"

// BuildTestChecklist generates the structured WP-2064 test coverage checklist
// tailored to the change's DiffProfile. Always includes test levels, case
// coverage, and test-quality checks; conditionally injects stronger techniques
// and each matching domain-specific checklist across all 8 WP-2064 domains.
func BuildTestChecklist(p DiffProfile) string {
	var b strings.Builder
	b.WriteString("\n\nUse this WP-2064 test coverage checklist as a focused lens over ONLY the changed code paths and their direct test files (skip bullets that do not apply to this diff; do not audit untouched modules; report concrete gaps backed by the code, not generic boilerplate; a clean pass with no leads is valid when tests thoroughly cover the change):\n")

	b.WriteString("\n### Always check — Test levels\n")
	b.WriteString("- Unit tests: functions, classes, and components in isolation\n")
	b.WriteString("- Integration tests: real interactions between modules, database, queues, and external services\n")
	b.WriteString("- End-to-end tests: full workflows through real entry points (HTTP, CLI, UI)\n")
	b.WriteString("- Contract tests: API, event, and interface shapes agreed between consumer and provider\n")
	b.WriteString("- Regression tests: each fixed bug has a behavioral test that fails without the fix\n")

	b.WriteString("\n### Always check — Case coverage\n")
	b.WriteString("- Happy path, negative cases (invalid input, rejected operations, expected failures), and boundary values (empty, zero, one, max, off-by-one, nil/missing)\n")
	b.WriteString("- Error handling (error responses, fallbacks, cleanup after failure) and state transitions (valid allowed, invalid refused)\n")
	b.WriteString("- Idempotency, ordering (out-of-order operations/events), interacting input combinations, negative space (no extra writes, no unauthorized access, no unwanted side effects), time/clock/expiry boundaries, and Unicode/malformed encoding\n")

	b.WriteString("\n### Always check — Quality of the tests themselves\n")
	b.WriteString("- Assertions verify real behavior (not just \"didn't throw\"); mocks do not replace the thing under test\n")
	b.WriteString("- Tests actually fail when the implementation breaks; no unjustified skipped/disabled/commented-out tests\n")
	b.WriteString("- No dependence on test order, wall-clock time, live network, or leaked shared state; tests exercise public behavior rather than private helpers\n")

	if p.Unknown || p.HasDomain(DomainParsersTransforms) || p.HasDomain(DomainDataPersistence) || p.HasDomain(DomainConcurrency) || len(p.CodeFiles) > 0 {
		b.WriteString("\n### Stronger techniques (where the code suits them)\n")
		b.WriteString("- Property-based tests (invariants over generated inputs for parsers, serializers, pure logic, data transforms)\n")
		b.WriteString("- Round-trip tests (encode/decode, serialize/deserialize, migrate up/down) and metamorphic/differential tests\n")
		b.WriteString("- Model-based/stateful tests (random operation sequences), fuzz tests (untrusted data parsers), mutation spot-checks, and reviewed snapshot/golden tests\n")
	}

	if p.HasDomain(DomainDataPersistence) {
		b.WriteString("\n### Domain: Data & persistence\n")
		b.WriteString("- Constraints: unique, foreign-key, not-null, and check constraints are enforced\n")
		b.WriteString("- Transactions: commit, rollback, and atomicity on mid-operation failure\n")
		b.WriteString("- Migrations: apply cleanly from prior schema and preserve existing data\n")
		b.WriteString("- Queries & caching: filtering, sorting, pagination edges, empty results, invalidation/expiry, and concurrent conflicting writes/locking/lost updates\n")
	}

	if p.HasDomain(DomainAPISecurity) {
		b.WriteString("\n### Domain: API & security\n")
		b.WriteString("- Schema validation & backward compatibility: requests/responses match declared schema; existing clients and stored data still work\n")
		b.WriteString("- Authentication & authorization: protected routes reject missing/expired/forged credentials; users cannot reach other users'/tenants' resources or escalate privilege\n")
		b.WriteString("- Injection, secrets & abuse: SQL/command/template/path-traversal/XSS/SSRF checked; secrets never leaked in responses, logs, or errors; rate limits, oversized inputs, and webhook signatures/retries/duplicates tested\n")
	}

	if p.HasDomain(DomainFailureResilience) {
		b.WriteString("\n### Domain: Failure & resilience\n")
		b.WriteString("- Fault injection & timeouts: dependency errors, bad responses, unavailable services, and slow deadlines handled cleanly\n")
		b.WriteString("- Retries & partial failure: retry limits, backoff, no retry of non-retryable errors, compensation/consistent state when step 2 of 3 fails\n")
		b.WriteString("- Connection loss, crash/restart recovery (no lost or duplicated work), graceful degradation, and backpressure\n")
	}

	if p.HasDomain(DomainConcurrency) {
		b.WriteString("\n### Domain: Concurrency\n")
		b.WriteString("- Race conditions under concurrent access to shared state (verified with -race)\n")
		b.WriteString("- Deadlocks/starvation under contention, duplicate/out-of-order messages, and lock/lease ownership & expiry\n")
	}

	if p.HasDomain(DomainJobsWorkflows) {
		b.WriteString("\n### Domain: Jobs & workflows\n")
		b.WriteString("- Lifecycle (create, run, complete, fail, cancel), scheduling/recurrence, and resume/checkpoint continuation after interruption\n")
		b.WriteString("- Duplicate execution prevention, dependency ordering, time/cost/token budgets, and context/result handoffs between steps or agents\n")
	}

	if p.HasDomain(DomainFrontendUI) {
		b.WriteString("\n### Domain: Frontend UI\n")
		b.WriteString("- Component rendering, events, and state changes; form validation and error display\n")
		b.WriteString("- Loading, empty, and error states; navigation/routes/history; accessibility (roles, labels, keyboard, focus) and desktop + mobile (390px) responsiveness\n")
	}

	if p.HasDomain(DomainConfigOps) {
		b.WriteString("\n### Domain: Configuration & operations\n")
		b.WriteString("- Config validation (missing/invalid fails clearly), feature flags (both states + defaults), health/readiness endpoints\n")
		b.WriteString("- Observability (key logs, metrics, trace IDs), clean startup/graceful shutdown resource release, and hot-path performance/N+1 checks\n")
	}

	if p.HasDomain(DomainParsersTransforms) {
		b.WriteString("\n### Domain: Parsers, codecs & data transforms\n")
		b.WriteString("- Malformed, truncated, oversized, empty, and adversarial Unicode inputs rejected or handled safely\n")
		b.WriteString("- Round-trip fidelity (encode→decode), unknown-field/strict-schema behavior, and deterministic normalization\n")
	}

	return b.String()
}
