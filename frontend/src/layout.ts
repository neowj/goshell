/**
 * 终端布局定义。
 *
 * 每种布局给出 capacity（最多几格）和「n 格时」的具体网格形状。
 * 之所以按格数分别定义，是因为会话数少于容量时不能留空轨道——
 * 两个会话选"三列"，应当是两列等分，而不是左右各占三分之一、右边空一块。
 */

export type LayoutId =
  | 'cols2'
  | 'cols3'
  | 'mainTop2'
  | 'rows2'
  | 'rows3'
  | 'grid2x2'
  | 'mainLeft2';

export type GridShape = {
  areas: string;
  cols: string;
  rows: string;
};

export type LayoutDef = {
  id: LayoutId;
  label: string;
  group: 'col' | 'row';
  capacity: number;
  shapes: Record<number, GridShape>;
  preview: string;
};

const single: GridShape = { areas: '"a"', cols: '1fr', rows: '1fr' };
const twoCols: GridShape = { areas: '"a b"', cols: '1fr 1fr', rows: '1fr' };
const twoRows: GridShape = { areas: '"a" "b"', cols: '1fr', rows: '1fr 1fr' };

const r = (x: number, y: number, w: number, h: number) =>
  `<rect x="${x}" y="${y}" width="${w}" height="${h}" rx="1.6"/>`;

export const LAYOUTS: LayoutDef[] = [
  {
    id: 'cols2',
    label: '双列并排',
    group: 'col',
    capacity: 2,
    shapes: { 1: single, 2: twoCols },
    preview: r(1.5, 2, 7.5, 12) + r(11, 2, 7.5, 12),
  },
  {
    id: 'cols3',
    label: '三列并排',
    group: 'col',
    capacity: 3,
    shapes: {
      1: single,
      2: twoCols,
      3: { areas: '"a b c"', cols: '1fr 1fr 1fr', rows: '1fr' },
    },
    preview: r(1, 2, 5.2, 12) + r(7.4, 2, 5.2, 12) + r(13.8, 2, 5.2, 12),
  },
  {
    id: 'mainTop2',
    label: '底部双列',
    group: 'col',
    capacity: 3,
    shapes: {
      1: single,
      2: { areas: '"a" "b"', cols: '1fr', rows: '1.7fr 1fr' },
      3: { areas: '"a a" "b c"', cols: '1fr 1fr', rows: '1.7fr 1fr' },
    },
    preview: r(1.5, 2, 17, 7) + r(1.5, 10.5, 7.8, 3.5) + r(10.7, 10.5, 7.8, 3.5),
  },
  {
    id: 'rows2',
    label: '双行上下',
    group: 'row',
    capacity: 2,
    shapes: { 1: single, 2: twoRows },
    preview: r(1.5, 2, 17, 5.6) + r(1.5, 8.4, 17, 5.6),
  },
  {
    id: 'rows3',
    label: '三行上下',
    group: 'row',
    capacity: 3,
    shapes: {
      1: single,
      2: twoRows,
      3: { areas: '"a" "b" "c"', cols: '1fr', rows: '1fr 1fr 1fr' },
    },
    preview: r(1.5, 1.8, 17, 3.6) + r(1.5, 6.2, 17, 3.6) + r(1.5, 10.6, 17, 3.6),
  },
  {
    id: 'grid2x2',
    label: '2×2 四宫格',
    group: 'row',
    capacity: 4,
    shapes: {
      1: single,
      2: twoCols,
      3: { areas: '"a a" "b c"', cols: '1fr 1fr', rows: '1fr 1fr' },
      4: { areas: '"a b" "c d"', cols: '1fr 1fr', rows: '1fr 1fr' },
    },
    preview:
      r(1.5, 2, 7.8, 5.6) + r(10.7, 2, 7.8, 5.6) + r(1.5, 8.4, 7.8, 5.6) + r(10.7, 8.4, 7.8, 5.6),
  },
  {
    id: 'mainLeft2',
    label: '右侧双行',
    group: 'row',
    capacity: 3,
    shapes: {
      1: single,
      2: { areas: '"a b"', cols: '1.7fr 1fr', rows: '1fr' },
      3: { areas: '"a b" "a c"', cols: '1.7fr 1fr', rows: '1fr 1fr' },
    },
    preview: r(1.5, 2, 11, 12) + r(13.5, 2, 5, 5.6) + r(13.5, 8.4, 5, 5.6),
  },
];

export function layoutById(id: LayoutId): LayoutDef {
  return LAYOUTS.find((l) => l.id === id) ?? LAYOUTS[0];
}

/** 取 n 个会话时的网格；n 超过容量时按容量算。 */
export function shapeFor(def: LayoutDef, n: number): GridShape {
  const count = Math.max(1, Math.min(n, def.capacity));
  return def.shapes[count] ?? single;
}
