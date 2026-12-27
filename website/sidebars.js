// @ts-check

/** @type {import('@docusaurus/plugin-content-docs').SidebarsConfig} */
module.exports = {
  docs: [
    'intro',
    'concepts',
    {
      type: 'category',
      label: 'Getting started',
      collapsed: false,
      link: { type: 'generated-index', slug: '/getting-started', description: 'Install the operator, give it Talos credentials and run a first rollout.' },
      items: [
        'getting-started/installation',
        'getting-started/credentials',
        'getting-started/first-plan',
        'getting-started/monitor-and-control',
      ],
    },
    {
      type: 'category',
      label: 'Guides',
      collapsed: false,
      link: { type: 'generated-index', slug: '/guides', description: 'One page per feature: what it does, how to configure it and how it behaves.' },
      items: [
        { type: 'category', label: 'Planning a rollout', collapsed: false, items: ['guides/rollout-groups', 'guides/maintenance-windows', 'guides/version-upgrades'] },
        { type: 'category', label: 'Safety', collapsed: false, items: ['guides/preflight-checks', 'guides/health-gate', 'guides/health-checks', 'guides/volume-detach', 'guides/image-pre-pull', 'guides/etcd-snapshot'] },
        { type: 'category', label: 'Automation', collapsed: false, items: ['guides/hooks', 'guides/auto-update', 'guides/promotion', 'guides/slack-approval'] },
        { type: 'category', label: 'Platforms', collapsed: false, items: ['guides/karpenter'] },
      ],
    },
    {
      type: 'category',
      label: 'Reference',
      collapsed: false,
      link: { type: 'generated-index', slug: '/reference', description: 'Fields, flags and sample manifests.' },
      items: ['reference/patchplan', 'reference/operator-flags', 'reference/examples'],
    },
    'troubleshooting',
    'development',
  ],
};
