package postgres

import (
	"context"
	"fmt"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
	"github.com/domainry/domainry-orm/sqlhost"
)

type harnessAtomicSQL struct {
	renderer query.Renderer
	args     []any
}

func (sql *harnessAtomicSQL) value(value any) string {
	sql.args = append(sql.args, value)
	return sql.renderer.Placeholder(len(sql.args))
}

func (sql *harnessAtomicSQL) assignments(values []agentdriver.HarnessAtomicAssignment) string {
	parts := make([]string, len(values))
	for index, assignment := range values {
		parts[index] = sql.renderer.Identifier(assignment.Column) + "=" + sql.value(assignment.Value)
	}
	return strings.Join(parts, ",")
}

func (sql *harnessAtomicSQL) values(values []any) string {
	parts := make([]string, len(values))
	for index, value := range values {
		parts[index] = sql.value(value)
	}
	return strings.Join(parts, ",")
}

func (sql *harnessAtomicSQL) predicate(predicate query.Predicate) (string, error) {
	statement, args, err := query.PreparePredicate(sql.renderer, predicate, len(sql.args))
	if err != nil {
		return "", err
	}
	sql.args = append(sql.args, args...)
	return statement, nil
}

func harnessAtomicColumns(renderer query.Renderer, columns []string) string {
	quoted := make([]string, len(columns))
	for index, column := range columns {
		quoted[index] = renderer.Identifier(column)
	}
	return strings.Join(quoted, ",")
}

// CommitHarnessAtomically is PostgreSQL's ordinary Run fast path. One CTE
// statement owns the Run CAS, optional Effect mutation and Journal insert, so
// no intermediate state can become visible and no explicit transaction round
// trips are required.
func (Engine) CommitHarnessAtomically(
	ctx context.Context,
	database sqlhost.Database,
	renderer query.Renderer,
	plan agentdriver.HarnessAtomicCommitPlan,
) (agentdriver.HarnessAtomicCommitResult, error) {
	if database == nil || renderer == nil {
		return agentdriver.HarnessAtomicCommitResult{Supported: true}, fmt.Errorf("PostgreSQL Harness atomic commit dependencies are invalid")
	}
	if err := plan.Validate(); err != nil {
		return agentdriver.HarnessAtomicCommitResult{Supported: true}, err
	}

	build := &harnessAtomicSQL{renderer: renderer}
	ctes := make([]string, 0, 4+len(plan.ProjectionUpdates)+len(plan.ProjectionInserts))
	effectCTE := ""
	effectRequired := false
	var effectPredicate string
	var err error
	if plan.EffectUpdate != nil {
		effectRequired = true
		effectPredicate, err = build.predicate(plan.EffectUpdate.Predicate)
		if err != nil {
			return agentdriver.HarnessAtomicCommitResult{Supported: true}, fmt.Errorf("build PostgreSQL Harness Effect eligibility: %w", err)
		}
		ctes = append(ctes, "eligible_effect AS MATERIALIZED (SELECT 1 AS eligible FROM "+renderer.Table(plan.EffectUpdate.Table)+" WHERE "+effectPredicate+" FOR UPDATE)")
	}

	runAssignments := build.assignments(plan.RunAssignments)
	runPredicate, err := build.predicate(plan.RunPredicate)
	if err != nil {
		return agentdriver.HarnessAtomicCommitResult{Supported: true}, fmt.Errorf("build PostgreSQL Harness Run CAS: %w", err)
	}
	if plan.EffectUpdate != nil {
		runPredicate += " AND EXISTS (SELECT 1 FROM eligible_effect)"
	}
	ctes = append(ctes, "updated_run AS (UPDATE "+renderer.Table(plan.RunTable)+" SET "+runAssignments+" WHERE "+runPredicate+" RETURNING 1 AS applied)")

	switch {
	case plan.EffectInsert != nil:
		effectRequired = true
		effectCTE = "effect_mutation"
		ctes = append(ctes, effectCTE+" AS (INSERT INTO "+renderer.Table(plan.EffectInsert.Table)+" ("+
			harnessAtomicColumns(renderer, plan.EffectInsert.Columns)+") SELECT "+build.values(plan.EffectInsert.Values)+
			" FROM updated_run RETURNING 1 AS applied)")
	case plan.EffectUpdate != nil:
		effectCTE = "effect_mutation"
		ctes = append(ctes, effectCTE+" AS (UPDATE "+renderer.Table(plan.EffectUpdate.Table)+" SET "+build.assignments(plan.EffectUpdate.Assignments)+
			" WHERE "+effectPredicate+" AND EXISTS (SELECT 1 FROM updated_run) RETURNING 1 AS applied)")
	}

	projectionFrom := "updated_run"
	if effectCTE != "" {
		projectionFrom = effectCTE
	}
	for index, update := range plan.ProjectionUpdates {
		predicate, predicateErr := build.predicate(update.Predicate)
		if predicateErr != nil {
			return agentdriver.HarnessAtomicCommitResult{Supported: true}, fmt.Errorf("build PostgreSQL Harness projection update %d: %w", index, predicateErr)
		}
		name := fmt.Sprintf("projection_update_%d", index)
		ctes = append(ctes, name+" AS (UPDATE "+renderer.Table(update.Table)+" SET "+build.assignments(update.Assignments)+
			" WHERE "+predicate+" AND EXISTS (SELECT 1 FROM "+projectionFrom+") RETURNING 1 AS applied)")
		projectionFrom = name
	}
	for index, insert := range plan.ProjectionInserts {
		name := fmt.Sprintf("projection_insert_%d", index)
		ctes = append(ctes, name+" AS (INSERT INTO "+renderer.Table(insert.Table)+" ("+
			harnessAtomicColumns(renderer, insert.Columns)+") SELECT "+build.values(insert.Values)+
			" FROM "+projectionFrom+" RETURNING 1 AS applied)")
		projectionFrom = name
	}
	ctes = append(ctes, "journal_write AS (INSERT INTO "+renderer.Table(plan.Journal.Table)+" ("+
		harnessAtomicColumns(renderer, plan.Journal.Columns)+") SELECT "+build.values(plan.Journal.Values)+" FROM "+projectionFrom+" RETURNING 1 AS applied)")

	effectCount := "0"
	expectedEffectCount := "0"
	if effectRequired {
		effectCount = "(SELECT count(*) FROM effect_mutation)"
		expectedEffectCount = "1"
	}
	statement := "WITH " + strings.Join(ctes, ",") +
		" SELECT CASE WHEN run_count=0 THEN 0 WHEN run_count=1 AND journal_count=1 AND effect_count=" + expectedEffectCount +
		" THEN 1 ELSE 1/(run_count-run_count) END FROM (SELECT (SELECT count(*) FROM updated_run) AS run_count," +
		"(SELECT count(*) FROM journal_write) AS journal_count," + effectCount + " AS effect_count) AS committed"
	var applied int
	if err = database.QueryRowContext(ctx, statement, build.args...).Scan(&applied); err != nil {
		return agentdriver.HarnessAtomicCommitResult{Supported: true}, fmt.Errorf("execute PostgreSQL Harness atomic commit: %w", err)
	}
	return agentdriver.HarnessAtomicCommitResult{Supported: true, Applied: applied == 1}, nil
}
