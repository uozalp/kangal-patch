import React from 'react';
import styles from './styles.module.css';

// kind: health | hooks | node | upgrade | done. optional phases only appear when their feature is in use.
const inPlace = [
  { name: 'HealthGate', kind: 'health' },
  { name: 'PreNodeHooks', kind: 'hooks', optional: true },
  { name: 'Pending', kind: 'node' },
  { name: 'Draining', kind: 'node' },
  { name: 'WaitingForVolumeDetach', kind: 'node', optional: true },
  { name: 'Upgrading', kind: 'upgrade' },
  { name: 'Rebooting', kind: 'upgrade' },
  { name: 'PostRebootHealth', kind: 'health' },
  { name: 'UpgradingKubernetes', kind: 'upgrade', optional: true },
  { name: 'ValidatingKubernetes', kind: 'upgrade', optional: true },
  { name: 'PostNodeHooks', kind: 'hooks', optional: true },
  { name: 'Completed', kind: 'done' },
];

const karpenter = [
  { name: 'HealthGate', kind: 'health' },
  { name: 'PreNodeHooks', kind: 'hooks', optional: true },
  { name: 'Releasing', kind: 'node' },
  { name: 'WaitingForReplacement', kind: 'node' },
  { name: 'PostNodeHooks', kind: 'hooks', optional: true },
  { name: 'Completed', kind: 'done' },
];

function Lane({ title, hint, phases }) {
  return (
    <div className={styles.lane}>
      <div className={styles.laneTitle}>
        {title} <span className={styles.hint}>{hint}</span>
      </div>
      <ol className={styles.flow} aria-label={title}>
        {phases.map((p) => (
          <li
            key={p.name}
            className={`${styles.phase} ${styles[p.kind]} ${p.optional ? styles.optional : ''}`}
            title={p.optional ? 'Only when the feature is in use' : undefined}>
            {p.name}
          </li>
        ))}
      </ol>
    </div>
  );
}

export default function PhaseFlow() {
  return (
    <div className={styles.root}>
      <Lane title="Patched in place" hint="the default" phases={inPlace} />
      <Lane title="Karpenter group" hint="nodes are replaced, not upgraded" phases={karpenter} />
      <div className={styles.legend}>
        <span className={`${styles.phase} ${styles.node}`}>Phase</span>
        <span className={`${styles.phase} ${styles.node} ${styles.optional}`}>Optional phase</span>
        <span>Any phase can end in <code>Failed</code>.</span>
      </div>
    </div>
  );
}
