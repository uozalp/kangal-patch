// @ts-check
const { themes } = require('prism-react-renderer');

const repo = 'https://github.com/uozalp/kangal-patch';

/** @type {import('@docusaurus/types').Config} */
module.exports = {
  title: 'KangalPatch',
  tagline: 'Safe, rolling upgrades for Talos Linux clusters',
  url: 'https://kangalpatch.ozalp.dk',
  baseUrl: '/',
  trailingSlash: true, // GitHub Pages serves /docs/x/index.html reliably
  favicon: 'favicon.png',
  onBrokenLinks: 'throw',
  onBrokenAnchors: 'throw',

  // .md files are plain Markdown, so <placeholders> and {braces} in the text need no escaping.
  // Name a file .mdx when it needs tabs or other components.
  markdown: { format: 'detect' },
  themes: [
    ['@easyops-cn/docusaurus-search-local', { hashed: true, docsRouteBasePath: '/docs', indexBlog: false }],
  ],

  presets: [
    [
      'classic',
      {
        docs: {
          routeBasePath: 'docs',
          sidebarPath: './sidebars.js',
          editUrl: `${repo}/edit/main/website/`,
          showLastUpdateTime: true,
          // Versions: run `npm run docusaurus docs:version 0.5.0` when a release is cut.
          // Until the first snapshot exists, the docs describe main.
        },
        blog: false,
        theme: { customCss: './src/css/custom.css' },
      },
    ],
  ],

  stylesheets: [
    'https://fonts.googleapis.com/css2?family=Bricolage+Grotesque:opsz,wght@12..96,600;12..96,700;12..96,800&family=IBM+Plex+Mono:wght@400;500&family=IBM+Plex+Sans:wght@400;500;600&display=swap',
  ],

  themeConfig: {
    image: 'logo.png',
    colorMode: { respectPrefersColorScheme: true },
    navbar: {
      title: 'KangalPatch',
      // The landing page is static/index.html, outside the docs app, so it needs a full page load.
      logo: { alt: 'KangalPatch', src: 'favicon.png', href: 'pathname:///', target: '_self' },
      items: [
        // The landing page is static/index.html, so pathname:// makes this a full page load.
        { href: 'pathname:///', label: 'Home', position: 'left', target: '_self', className: 'link-no-icon' },
        { type: 'docSidebar', sidebarId: 'docs', label: 'Docs', position: 'left' },
        { to: '/docs/guides', label: 'Guides', position: 'left' },
        { to: '/docs/reference/patchplan', label: 'Reference', position: 'left' },
        // { type: 'docsVersionDropdown', position: 'right' },  // enable with the first version snapshot
        { href: `${repo}/releases`, label: 'Releases', position: 'right' },
        { href: repo, label: 'GitHub', position: 'right' },
      ],
    },
    footer: {
      links: [
        {
          title: 'Docs',
          items: [
            { label: 'Home', href: 'pathname:///', target: '_self', className: 'link-no-icon' },
            { label: 'Installation', to: '/docs/getting-started/installation' },
            { label: 'Guides', to: '/docs/guides' },
            { label: 'PatchPlan reference', to: '/docs/reference/patchplan' },
          ],
        },
        {
          title: 'Project',
          items: [
            { label: 'GitHub', href: repo },
            { label: 'Releases', href: `${repo}/releases` },
            { label: 'Issues', href: `${repo}/issues` },
          ],
        },
      ],
      copyright: 'KangalPatch is released under the MIT License.',
    },
    docs: { sidebar: { hideable: true } },
    tableOfContents: { minHeadingLevel: 2, maxHeadingLevel: 3 },
    prism: {
      theme: themes.github,
      // Dracula has no colour for YAML keys (Prism tags them "atrule"), numbers or booleans.
      darkTheme: {
        ...themes.dracula,
        styles: [
          ...themes.dracula.styles,
          { types: ['atrule'], style: { color: 'rgb(139, 233, 253)' } },
          { types: ['number', 'boolean'], style: { color: 'rgb(189, 147, 249)' } },
        ],
      },
      additionalLanguages: ['bash', 'yaml', 'json', 'hcl', 'go'],
    },
  },
};
