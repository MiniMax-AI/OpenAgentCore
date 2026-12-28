import React from 'react';

// The Console's small line icons: one stroke weight, drawn on a 24 grid.
export type IconName =
  | 'refresh'
  | 'plus'
  | 'copy'
  | 'check'
  | 'more'
  | 'trash'
  | 'archive'
  | 'pencil'
  | 'download'
  | 'upload'
  | 'back'
  | 'updown'
  | 'down'
  | 'up'
  | 'signout'
  | 'sun'
  | 'moon'
  | 'monitor'
  | 'inbox'
  | 'open'
  | 'ban'
  | 'x'
  | 'alert'
  | 'key'
  | 'play'
  | 'pause'
  | 'list'
  | 'layers'
  | 'power';

const PATHS: Record<IconName, React.ReactNode> = {
  refresh: (
    <>
      <path d="M3 12a9 9 0 0 1 15.5-6.2L21 8" /><path d="M21 3v5h-5" />
      <path d="M21 12a9 9 0 0 1-15.5 6.2L3 16" /><path d="M3 21v-5h5" />
    </>
  ),
  plus: (<><path d="M12 5v14" /><path d="M5 12h14" /></>),
  copy: (
    <>
      <rect x="9" y="9" width="12" height="12" rx="2" />
      <path d="M5 15V5a2 2 0 0 1 2-2h10" />
    </>
  ),
  check: <path d="m5 12.5 4.5 4.5L19 7.5" />,
  more: (<><circle cx="5" cy="12" r="1.2" /><circle cx="12" cy="12" r="1.2" /><circle cx="19" cy="12" r="1.2" /></>),
  trash: (
    <>
      <path d="M4 7h16" /><path d="M9 7V4h6v3" />
      <path d="M6 7l1 13h10l1-13" /><path d="M10 11v6" /><path d="M14 11v6" />
    </>
  ),
  archive: (
    <>
      <rect x="3" y="4" width="18" height="5" rx="1" />
      <path d="M5 9v10a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1V9" /><path d="M10 13h4" />
    </>
  ),
  pencil: (<><path d="M4 20h4L19 9l-4-4L4 16z" /><path d="m13.5 6.5 4 4" /></>),
  download: (<><path d="M12 4v11" /><path d="m7 11 5 5 5-5" /><path d="M5 20h14" /></>),
  upload: (<><path d="M12 16V5" /><path d="m7 9 5-5 5 5" /><path d="M5 20h14" /></>),
  back: <path d="m14.5 6-6 6 6 6" />,
  updown: (<><path d="m8 9 4-4 4 4" /><path d="m8 15 4 4 4-4" /></>),
  down: <path d="m6 9 6 6 6-6" />,
  up: <path d="m6 15 6-6 6 6" />,
  signout: (
    <>
      <path d="M10 4H6a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h4" />
      <path d="M15 8l4 4-4 4" /><path d="M19 12H9" />
    </>
  ),
  sun: (
    <>
      <circle cx="12" cy="12" r="4" />
      <path d="M12 2v2" /><path d="M12 20v2" /><path d="M2 12h2" /><path d="M20 12h2" />
      <path d="m4.9 4.9 1.4 1.4" /><path d="m17.7 17.7 1.4 1.4" /><path d="m4.9 19.1 1.4-1.4" /><path d="m17.7 6.3 1.4-1.4" />
    </>
  ),
  moon: <path d="M20 14.5A8 8 0 0 1 9.5 4a8 8 0 1 0 10.5 10.5z" />,
  monitor: (<><rect x="3" y="4" width="18" height="12" rx="2" /><path d="M8 20h8" /><path d="M12 16v4" /></>),
  inbox: (
    <>
      <path d="M3 13h5l1.5 3h5L16 13h5" />
      <path d="M5.5 5h13L21 13v5a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1v-5z" />
    </>
  ),
  open: (<><path d="M9 5H5v14h14v-4" /><path d="M13 5h6v6" /><path d="m19 5-8 8" /></>),
  ban: (<><circle cx="12" cy="12" r="9" /><path d="m5.6 5.6 12.8 12.8" /></>),
  x: (<><path d="M6 6l12 12" /><path d="M18 6 6 18" /></>),
  key: (<><circle cx="8" cy="15" r="4" /><path d="m11 12 9-9" /><path d="m16 7 3 3" /></>),
  play: <path d="M7 5v14l12-7z" />,
  pause: (<><path d="M8 5v14" /><path d="M16 5v14" /></>),
  list: (<><path d="M9 6h11" /><path d="M9 12h11" /><path d="M9 18h11" /><path d="M4.5 6v.01" /><path d="M4.5 12v.01" /><path d="M4.5 18v.01" /></>),
  layers: (<><path d="m12 3 9 5-9 5-9-5z" /><path d="m3 13 9 5 9-5" /></>),
  power: (<><path d="M12 3v9" /><path d="M6.3 7.2a8 8 0 1 0 11.4 0" /></>),
  alert: (<><circle cx="12" cy="12" r="9" /><path d="M12 7.5v5.5" /><path d="M12 16.5v.01" /></>),
};

export const Icon: React.FC<{ name: IconName; size?: number }> = ({ name, size = 16 }) => (
  <svg
    className="icon"
    width={size}
    height={size}
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    strokeWidth={1.75}
    strokeLinecap="round"
    strokeLinejoin="round"
    aria-hidden="true"
  >
    {PATHS[name]}
  </svg>
);
