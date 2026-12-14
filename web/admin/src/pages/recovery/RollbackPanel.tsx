import { CommandBlock } from './CommandBlock';
import {
  buildRollbackCommands,
  getScenarioMeta,
  type DeploymentScenario,
} from './recoveryHelpers';

export interface RollbackPanelProps {
  scenario: DeploymentScenario;
  sanitizedTag: string;
}

export function RollbackPanel({ scenario, sanitizedTag }: RollbackPanelProps) {
  const scenarioMeta = getScenarioMeta(scenario);
  const rollbackCommands = buildRollbackCommands(scenario, sanitizedTag);

  return (
    <section
      className="panel recovery-rollback-panel"
      aria-labelledby="recovery-rollback-heading"
      data-testid="recovery-rollback-panel"
    >
      <div className="panel-header">
        <div>
          <div className="recovery-section-kicker">
            <span className="badge badge-warn">ROLLBACK RUNBOOK</span>
            <span className="badge badge-neutral">{scenarioMeta.label}</span>
          </div>
          <h2 id="recovery-rollback-heading" className="panel-title">
            Offline Rollback Procedure
          </h2>
          <p className="panel-subtitle">
            Use this sequence if post-restore verification fails, schema versions diverge, or
            required objects/grants do not match expectations.
          </p>
        </div>
      </div>

      <ul className="recovery-caution-list">
        <li>
          Stop every serving <code>goby</code> and <code>goby-worker</code> process before switching
          storage or running a rollback restore — never roll back against a serving cluster.
        </li>
        <li>
          If user or admin traffic was briefly routed to the restored cluster, record and reconcile
          intervening writes before discarding the failed generation.
        </li>
        <li>
          Switch back to the retained matching binaries alongside your preserved pre-restore
          PostgreSQL volume and CAS BlobStore (or restore the pre-restore safety archive captured
          before cutover).
        </li>
        <li>
          Restart all replicas consistently with the rolled-back generation and confirm{' '}
          <code>/healthz</code> returns <code>200 OK</code> and <code>goby-search</code> reports
          ready before re-enabling ingress traffic.
        </li>
      </ul>

      <div className="recovery-cmd-stack">
        {rollbackCommands.map((cmd) => (
          <CommandBlock key={cmd.id} item={cmd} />
        ))}
      </div>
    </section>
  );
}
