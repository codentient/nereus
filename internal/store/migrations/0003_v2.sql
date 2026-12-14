-- v2: per-agent and per-task spending caps (governance).
--
-- Caps are denominated in the cost runs record (runs.cost_cents), per the
-- governance spec: "a spending cap per agent and per task, denominated in
-- the cost recorded by runs." NULL means no cap — the agent or task is
-- never budget-exhausted.
--
-- cost_cents stays 0 until a pricing source exists (usage is recorded as
-- token counts, never guessed prices), so a cap only binds once runs
-- record real cost. The check and the skipped-wake record are built now
-- and activate with pricing; until then recorded spend is 0 and no cap is
-- reachable, which is the honest state, not a gap.

ALTER TABLE agents ADD COLUMN budget_cap_cents INTEGER;
ALTER TABLE tasks ADD COLUMN budget_cap_cents INTEGER;
