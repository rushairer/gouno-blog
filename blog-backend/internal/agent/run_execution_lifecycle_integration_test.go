package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rushairer/blog-backend/internal/agent/domain"
	agentrepository "github.com/rushairer/blog-backend/internal/agent/repository"
	"github.com/rushairer/blog-backend/internal/dbtx"
	"github.com/rushairer/blog-backend/internal/testsupport"
)

func newExecutionFixture(t *testing.T) (*sql.DB, int64, int64) {
	t.Helper()
	db := testsupport.OpenTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	principalID := testsupport.Principal(t, db)
	var agentID, versionID int64
	if err := db.QueryRow(`INSERT INTO ai_agents(name,skill_version_id,creation_origin,created_by_principal_id)
		SELECT $1,id,'human',$2 FROM ai_skill_versions ORDER BY id LIMIT 1
		RETURNING id,skill_version_id`, fmt.Sprintf("execution-fence-%d", time.Now().UnixNano()), principalID).Scan(&agentID, &versionID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM ai_agent_runs WHERE agent_id=$1`, agentID); err != nil {
			t.Errorf("cleanup runs: %v", err)
		}
		if _, err := db.Exec(`DELETE FROM ai_agent_run_usage_archive WHERE agent_id=$1`, agentID); err != nil {
			t.Errorf("cleanup archived usage: %v", err)
		}
		if _, err := db.Exec(`DELETE FROM ai_agents WHERE id=$1`, agentID); err != nil {
			t.Errorf("cleanup agent: %v", err)
		}
	})
	return db, agentID, versionID
}

func createExecutionRun(t *testing.T, db *sql.DB, agentID, versionID int64, status domain.AgentRunStatus, input, output int64) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`INSERT INTO ai_agent_runs(agent_id,trigger_type,status,provider,model,skill_version_id,input_tokens,output_tokens)
		VALUES($1,'manual',$2,'openai','test',$3,$4,$5) RETURNING id`,
		agentID, status, versionID, input, output).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAgentExecutionClaimAndTerminalFence(t *testing.T) {
	db, agentID, versionID := newExecutionFixture(t)
	ctx := context.Background()
	repo := agentrepository.NewRunRepository(db)
	lifecycle := NewRunLifecycle(dbtx.NewTransactor(db, nil), repo, agentrepository.NewMediaCandidateRepository(db))
	id := createExecutionRun(t, db, agentID, versionID, domain.AgentRunQueued, 0, 0)
	if err := lifecycle.FinishRun(ctx, id, domain.AgentRunFailed, "", 0, 0, nil, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unclaimed run could be finished: %v", err)
	}

	const workers = 8
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- repo.StartRun(ctx, id, false)
		}()
	}
	wg.Wait()
	close(results)
	claimed := 0
	for err := range results {
		if err == nil {
			claimed++
		} else if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("claim failure: %v", err)
		}
	}
	if claimed != 1 {
		t.Fatalf("claimed by %d workers", claimed)
	}
	if err := lifecycle.FinishRun(ctx, id, domain.AgentRunSucceeded, "confirmed", 13, 5, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.StartRun(ctx, id, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("completed run was reclaimed: %v", err)
	}
	if err := lifecycle.FinishRun(ctx, id, domain.AgentRunFailed, "overwritten", 0, 0, nil, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("terminal run was overwritten: %v", err)
	}
	run, err := repo.GetRun(ctx, id)
	if err != nil || run.Status != domain.AgentRunSucceeded || run.OutputSummary != "confirmed" ||
		run.InputTokens != 13 || run.OutputTokens != 5 || run.FinishedAt == nil {
		t.Fatalf("terminal evidence changed: run=%#v err=%v", run, err)
	}
}

func TestAgentMonthlyUsageIncludesActiveFailedAndLegacyWithoutDoubleCounting(t *testing.T) {
	db, agentID, versionID := newExecutionFixture(t)
	ctx := context.Background()
	repo := agentrepository.NewRunRepository(db)
	lifecycle := NewRunLifecycle(dbtx.NewTransactor(db, nil), repo, agentrepository.NewMediaCandidateRepository(db))
	// Legacy aggregate without usage events.
	createExecutionRun(t, db, agentID, versionID, domain.AgentRunSucceeded, 5, 2)
	// Failed run retained observed tokens even though the usage insert was unconfirmed.
	createExecutionRun(t, db, agentID, versionID, domain.AgentRunFailed, 10, 3)
	// Cancelled run with terminal totals and matching ledger.
	cancelled := createExecutionRun(t, db, agentID, versionID, domain.AgentRunCancelled, 6, 4)
	// Older run is outside the existing run-creation-month accounting policy.
	old := createExecutionRun(t, db, agentID, versionID, domain.AgentRunSucceeded, 1000, 500)
	if _, err := db.Exec(`UPDATE ai_agent_runs SET created_at=date_trunc('month', NOW()) - INTERVAL '1 day' WHERE id=$1`, old); err != nil {
		t.Fatal(err)
	}
	active := createExecutionRun(t, db, agentID, versionID, domain.AgentRunQueued, 0, 0)
	if err := repo.StartRun(ctx, active, false); err != nil {
		t.Fatal(err)
	}
	usage := func(id, input, output int64, sequence int) {
		t.Helper()
		event := &domain.UsageEvent{RunID: id, RequestID: fmt.Sprintf("run-fence-%d-%d", id, sequence),
			Provider: "openai", Model: "test", InputTokens: input, OutputTokens: output, CompletedAt: time.Now().UTC()}
		if err := repo.RecordUsage(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	usage(cancelled, 6, 4, 1)
	usage(active, 7, 3, 1)
	usage(active, 2, 1, 2)
	assertTotal := func(want int64) {
		t.Helper()
		got, err := repo.MonthlyTokenUsage(ctx, agentID)
		if err != nil || got != want {
			t.Fatalf("monthly total=%d want=%d err=%v", got, want, err)
		}
	}
	assertTotal(43)
	if err := lifecycle.FinishRun(ctx, active, domain.AgentRunFailed, "", 9, 4, nil, nil); err != nil {
		t.Fatal(err)
	}
	assertTotal(43)
}

type failingRunUsageSync struct {
	RunLifecycleMediaStore
}

var errRunUsageSync = errors.New("injected failure after media token update")

func (s failingRunUsageSync) SyncRunTokenUsageTx(ctx context.Context, tx *sql.Tx, id, input, output int64) error {
	if err := s.RunLifecycleMediaStore.SyncRunTokenUsageTx(ctx, tx, id, input, output); err != nil {
		return err
	}
	return errRunUsageSync
}

func TestAgentTerminalAndMediaUsageCommitTogether(t *testing.T) {
	db, agentID, versionID := newExecutionFixture(t)
	ctx := context.Background()
	repo := agentrepository.NewRunRepository(db)
	media := agentrepository.NewMediaCandidateRepository(db)
	id := createExecutionRun(t, db, agentID, versionID, domain.AgentRunQueued, 0, 0)
	if err := repo.StartRun(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	var postID, candidateID int64
	if err := db.QueryRow(`INSERT INTO posts(title,slug,content,status) VALUES('execution fence',$1,'','draft') RETURNING id`,
		fmt.Sprintf("execution-fence-%d", id)).Scan(&postID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM ai_media_candidates WHERE post_id=$1`, postID)
		_, _ = db.Exec(`DELETE FROM posts WHERE id=$1`, postID)
	})
	if err := db.QueryRow(`INSERT INTO ai_media_candidates(post_id,source_run_id,brief,provider,model,generation_status,input_tokens,output_tokens)
		VALUES($1,$2,'brief','openai','test','brief_ready',0,0) RETURNING id`, postID, id).Scan(&candidateID); err != nil {
		t.Fatal(err)
	}
	lifecycle := NewRunLifecycle(dbtx.NewTransactor(db, nil), repo, failingRunUsageSync{media})
	if err := lifecycle.FinishRun(ctx, id, domain.AgentRunFailed, "", 17, 4, nil, nil); !errors.Is(err, errRunUsageSync) {
		t.Fatalf("expected injected rollback: %v", err)
	}
	run, err := repo.GetRun(ctx, id)
	if err != nil || run.Status != domain.AgentRunRunning || run.InputTokens != 0 || run.FinishedAt != nil {
		t.Fatalf("run escaped rollback: %#v err=%v", run, err)
	}
	var input, output int64
	if err := db.QueryRow(`SELECT input_tokens,output_tokens FROM ai_media_candidates WHERE id=$1`, candidateID).Scan(&input, &output); err != nil || input != 0 || output != 0 {
		t.Fatalf("media escaped rollback: input=%d output=%d err=%v", input, output, err)
	}

	// This is a deterministic, locally proven rollback in a disposable DB,
	// not a production policy to replay an ambiguous finalization.
	lifecycle = NewRunLifecycle(dbtx.NewTransactor(db, nil), repo, media)
	if err := lifecycle.FinishRun(ctx, id, domain.AgentRunFailed, "", 17, 4, nil, nil); err != nil {
		t.Fatal(err)
	}
	run, err = repo.GetRun(ctx, id)
	if err != nil || run.Status != domain.AgentRunFailed || run.InputTokens != 17 || run.OutputTokens != 4 {
		t.Fatalf("run terminal evidence missing: %#v err=%v", run, err)
	}
	if err := db.QueryRow(`SELECT input_tokens,output_tokens FROM ai_media_candidates WHERE id=$1`, candidateID).Scan(&input, &output); err != nil || input != 17 || output != 4 {
		t.Fatalf("media usage not synchronized: input=%d output=%d err=%v", input, output, err)
	}
}

func TestAgentMonthlyUsageSurvivesRunDeletionWithoutDoubleCounting(t *testing.T) {
	db, agentID, versionID := newExecutionFixture(t)
	ctx := context.Background()
	repo := agentrepository.NewRunRepository(db)
	lifecycle := NewRunLifecycle(dbtx.NewTransactor(db, nil), repo, agentrepository.NewMediaCandidateRepository(db))

	// Legacy/terminal aggregate dominates the request ledger.
	aggregateRun := createExecutionRun(t, db, agentID, versionID, domain.AgentRunSucceeded, 20, 5)
	if err := repo.RecordUsage(ctx, &domain.UsageEvent{
		RunID: aggregateRun, RequestID: fmt.Sprintf("archive-%d-aggregate", aggregateRun),
		Provider: "openai", Model: "test", InputTokens: 8, OutputTokens: 3, CompletedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	// A request ledger may dominate a stale terminal aggregate.
	ledgerRun := createExecutionRun(t, db, agentID, versionID, domain.AgentRunFailed, 1, 1)
	for i, event := range []domain.UsageEvent{
		{InputTokens: 4, OutputTokens: 2},
		{InputTokens: 3, OutputTokens: 1},
	} {
		event.RunID = ledgerRun
		event.RequestID = fmt.Sprintf("archive-%d-ledger-%d", ledgerRun, i)
		event.Provider, event.Model, event.CompletedAt = "openai", "test", time.Now().UTC()
		if err := repo.RecordUsage(ctx, &event); err != nil {
			t.Fatal(err)
		}
	}
	// A zero observation is not archived as proof of zero Provider billing.
	zeroRun := createExecutionRun(t, db, agentID, versionID, domain.AgentRunSucceeded, 0, 0)
	// Preserve the existing run-creation-month boundary through deletion.
	oldRun := createExecutionRun(t, db, agentID, versionID, domain.AgentRunSucceeded, 1000, 500)
	if _, err := db.Exec(`UPDATE ai_agent_runs SET created_at=date_trunc('month', NOW()) - INTERVAL '1 day' WHERE id=$1`, oldRun); err != nil {
		t.Fatal(err)
	}

	assertTotal := func(want int64) {
		t.Helper()
		got, err := repo.MonthlyTokenUsage(ctx, agentID)
		if err != nil || got != want {
			t.Fatalf("monthly usage=%d want=%d err=%v", got, want, err)
		}
	}
	assertTotal(35)
	for _, id := range []int64{aggregateRun, ledgerRun, zeroRun, oldRun} {
		if err := lifecycle.DeleteRun(ctx, id); err != nil {
			t.Fatalf("delete run %d: %v", id, err)
		}
	}
	assertTotal(35)

	var archived, retainedZero, oldArchived int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ai_agent_run_usage_archive WHERE agent_id=$1`, agentID).Scan(&archived); err != nil {
		t.Fatal(err)
	}
	if archived != 3 {
		t.Fatalf("expected aggregate, ledger and old run snapshots; got %d", archived)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ai_agent_run_usage_archive WHERE source_run_id=$1`, zeroRun).Scan(&retainedZero); err != nil {
		t.Fatal(err)
	}
	if retainedZero != 0 {
		t.Fatal("zero-token run must not be represented as proof of zero billing")
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ai_agent_run_usage_archive WHERE source_run_id=$1 AND run_created_at < date_trunc('month', NOW())`, oldRun).Scan(&oldArchived); err != nil {
		t.Fatal(err)
	}
	if oldArchived != 1 {
		t.Fatal("archive must retain original run creation time")
	}
	var usageRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ai_usage_events WHERE run_id IN ($1,$2)`, aggregateRun, ledgerRun).Scan(&usageRows); err != nil {
		t.Fatal(err)
	}
	if usageRows != 0 {
		t.Fatalf("request ledger should follow existing cascade deletion policy: %d", usageRows)
	}
}

func TestAgentRunUsageArchiveRollsBackWithRunDeletion(t *testing.T) {
	db, agentID, versionID := newExecutionFixture(t)
	ctx := context.Background()
	repo := agentrepository.NewRunRepository(db)
	id := createExecutionRun(t, db, agentID, versionID, domain.AgentRunSucceeded, 14, 6)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ai_agent_runs WHERE id=$1`, id); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	var archived int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_agent_run_usage_archive WHERE source_run_id=$1`, id).Scan(&archived); err != nil || archived != 1 {
		_ = tx.Rollback()
		t.Fatalf("delete trigger did not archive in transaction: count=%d err=%v", archived, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var status domain.AgentRunStatus
	if err := db.QueryRowContext(ctx, `SELECT status FROM ai_agent_runs WHERE id=$1`, id).Scan(&status); err != nil || status != domain.AgentRunSucceeded {
		t.Fatalf("rollback did not restore run: status=%s err=%v", status, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_agent_run_usage_archive WHERE source_run_id=$1`, id).Scan(&archived); err != nil || archived != 0 {
		t.Fatalf("rollback did not restore archive: count=%d err=%v", archived, err)
	}
	if total, err := repo.MonthlyTokenUsage(ctx, agentID); err != nil || total != 20 {
		t.Fatalf("rollback changed monthly usage: total=%d err=%v", total, err)
	}
}

func TestAgentExecutionClaimMatchesPersistedWorkflowMode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		parent    bool
		version   bool
		preview   bool
		claimable bool
	}{
		{"standalone live", false, false, false, true},
		{"live child", true, true, false, true},
		{"preview child", true, true, true, true},
		{"missing parent", false, true, false, false},
		{"missing version", true, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, agentID, skillVersionID := newExecutionFixture(t)
			ctx := context.Background()
			repo := agentrepository.NewRunRepository(db)
			var workflowVersionID int64
			if err := db.QueryRow(`SELECT id FROM ai_workflow_versions ORDER BY id LIMIT 1`).Scan(&workflowVersionID); err != nil {
				t.Fatal(err)
			}
			run := &domain.AgentRun{
				AgentID: agentID, TriggerType: domain.AgentTriggerManual, Status: domain.AgentRunQueued,
				Provider: "openai", Model: "test", SkillVersionID: &skillVersionID,
			}
			if tc.parent {
				var parentID int64
				if err := db.QueryRow(`INSERT INTO ai_workflow_runs(workflow_id,workflow_version_id,dry_run,status)
					SELECT workflow_id,id,$2,'running' FROM ai_workflow_versions WHERE id=$1 RETURNING id`,
					workflowVersionID, tc.preview).Scan(&parentID); err != nil {
					t.Fatal(err)
				}
				run.WorkflowRunID = &parentID
				t.Cleanup(func() {
					if _, err := db.Exec(`DELETE FROM ai_workflow_runs WHERE id=$1`, parentID); err != nil {
						t.Errorf("cleanup parent: %v", err)
					}
				})
			}
			if tc.version {
				run.WorkflowVersionID = &workflowVersionID
			}
			if tc.parent && tc.version {
				stepID, iteration := "model", -1
				run.WorkflowStepID, run.WorkflowIteration = &stepID, &iteration
			}
			if err := repo.CreateRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.Exec(`DELETE FROM ai_agent_runs WHERE id=$1`, run.ID); err != nil {
					t.Errorf("cleanup child: %v", err)
				}
			})
			assertQueued := func() {
				t.Helper()
				observed, err := repo.GetRun(ctx, run.ID)
				if err != nil || observed.Status != domain.AgentRunQueued || observed.StartedAt != nil {
					t.Fatalf("rejected claim changed row: run=%#v err=%v", observed, err)
				}
			}
			if err := repo.StartRun(ctx, run.ID, !tc.preview); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("wrong mode claimed run: %v", err)
			}
			assertQueued()
			err := repo.StartRun(ctx, run.ID, tc.preview)
			if !tc.claimable {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("incomplete Workflow identity claimed run: %v", err)
				}
				assertQueued()
				return
			}
			if err != nil {
				t.Fatalf("correct mode could not claim: %v", err)
			}
			observed, err := repo.GetRun(ctx, run.ID)
			if err != nil || observed.Status != domain.AgentRunRunning || observed.StartedAt == nil {
				t.Fatalf("correct claim not persisted: run=%#v err=%v", observed, err)
			}
		})
	}
}


// Workflow model admission evidence is retained independently from child Run
// deletion. A duplicate or unconfirmed coordinate can never claim as standalone.
func TestWorkflowModelAdmissionRetainsExactCoordinate(t *testing.T) {
	db, agentID, skillVersionID := newExecutionFixture(t)
	ctx := context.Background()
	repo := agentrepository.NewRunRepository(db)
	var parentID, versionID int64
	if err := db.QueryRow(`INSERT INTO ai_workflow_runs(workflow_id,workflow_version_id,dry_run,status)
		SELECT workflow_id,id,false,'running' FROM ai_workflow_versions ORDER BY id LIMIT 1
		RETURNING id,workflow_version_id`).Scan(&parentID, &versionID); err != nil {
		t.Fatal(err)
	}
	var childIDs []int64
	t.Cleanup(func() {
		for _, id := range childIDs {
			if _, err := db.Exec(`DELETE FROM ai_agent_runs WHERE id=$1`, id); err != nil {
				t.Errorf("cleanup child %d: %v", id, err)
			}
		}
		if _, err := db.Exec(`DELETE FROM ai_workflow_runs WHERE id=$1`, parentID); err != nil {
			t.Errorf("cleanup parent: %v", err)
		}
	})
	makeRun := func(stepID string, iteration int) *domain.AgentRun {
		return &domain.AgentRun{
			AgentID: agentID, TriggerType: domain.AgentTriggerManual, Status: domain.AgentRunQueued,
			Provider: "openai", Model: "test", SkillVersionID: &skillVersionID,
			WorkflowRunID: &parentID, WorkflowVersionID: &versionID,
			WorkflowStepID: &stepID, WorkflowIteration: &iteration,
		}
	}
	first := makeRun("model", 0)
	if err := repo.CreateRun(ctx, first); err != nil {
		t.Fatal(err)
	}
	childIDs = append(childIDs, first.ID)
	observed, err := repo.GetRun(ctx, first.ID)
	if err != nil || observed.WorkflowStepID == nil || *observed.WorkflowStepID != "model" ||
		observed.WorkflowIteration == nil || *observed.WorkflowIteration != 0 {
		t.Fatalf("coordinate not observed: run=%#v err=%v", observed, err)
	}
	assertDuplicate := func() {
		t.Helper()
		duplicate := makeRun("model", 0)
		if err := repo.CreateRun(ctx, duplicate); err == nil || duplicate.ID != 0 {
			t.Fatalf("duplicate coordinate admitted: id=%d err=%v", duplicate.ID, err)
		}
	}
	assertDuplicate()
	if err := repo.StartRun(ctx, first.ID, false); err != nil {
		t.Fatalf("matching retained admission could not claim child: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM ai_agent_runs WHERE id=$1`, first.ID); err != nil {
		t.Fatal(err)
	}
	assertDuplicate()

	second := makeRun("model", 1)
	if err := repo.CreateRun(ctx, second); err != nil {
		t.Fatal(err)
	}
	childIDs = append(childIDs, second.ID)
	if _, err := db.Exec(`UPDATE ai_agent_runs SET workflow_run_id=NULL,workflow_version_id=NULL WHERE id=$1`, second.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.StartRun(ctx, second.ID, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("bound child became standalone: %v", err)
	}

	third := makeRun("model", 2)
	if _, err := db.Exec(`UPDATE ai_workflow_runs SET status='cancelled' WHERE id=$1`, parentID); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateRun(ctx, third); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("inactive parent admitted child: %v", err)
	}
}
