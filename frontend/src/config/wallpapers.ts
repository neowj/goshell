/**
 * 内置壁纸清单。
 *
 * 新增一张壁纸只需要：把图放进 assets/wallpapers/，然后在下面的数组里加一行。
 * 主程序不认识具体是哪张图，只按 id 查表、把字段拼成 CSS。
 */

import lakeDusk from '../assets/wallpapers/lake-dusk.jpg?url';
import cityNight from '../assets/wallpapers/city-night.jpg?url';
import liRiver from '../assets/wallpapers/li-river.jpg?url';
import glassBridge from '../assets/wallpapers/glass-bridge.jpg?url';
import seaOfClouds from '../assets/wallpapers/sea-of-clouds.jpg?url';
import inkPeaks from '../assets/wallpapers/ink-peaks.jpg?url';
import mountainPavilion from '../assets/wallpapers/mountain-pavilion.jpg?url';
import westLake from '../assets/wallpapers/west-lake.jpg?url';

export type Wallpaper = {
  id: string;
  name: string;
  /** 图片地址。纯色壁纸留空。 */
  src?: string;
  /** 纯色 / 渐变的 CSS 值。 */
  color?: string;
  /** 背景定位，用来从同一张图里裁出不同构图。 */
  position?: string;
  /** 背景缩放倍数，配合 position 做特写。 */
  scale?: number;
  /** 叠加的 CSS 滤镜，用来做色调变体。 */
  filter?: string;
};

/** 首次启动使用的壁纸。 */
export const DEFAULT_WALLPAPER_ID = 'lake-dusk';

// 共 8 项，全部是独立图片。关掉壁纸由上方的开关负责（background = 'none'），
// 不占用这里的格子，否则数量会跟着状态变。
export const WALLPAPERS: Wallpaper[] = [
  { id: 'lake-dusk', name: '湖畔暮色', src: lakeDusk },
  { id: 'city-night', name: '江城夜色', src: cityNight },
  { id: 'li-river', name: '漓江春色', src: liRiver },
  { id: 'glass-bridge', name: '云端天桥', src: glassBridge },
  { id: 'sea-of-clouds', name: '云海群峰', src: seaOfClouds },
  { id: 'ink-peaks', name: '水墨石林', src: inkPeaks },
  { id: 'mountain-pavilion', name: '山顶亭阁', src: mountainPavilion },
  { id: 'west-lake', name: '西湖荷韵', src: westLake },
];

/** 按 id 取壁纸，未知 id 回退到默认值（旧配置不会白屏）。 */
export function wallpaperById(id: string): Wallpaper {
  return WALLPAPERS.find((w) => w.id === id) ?? WALLPAPERS[0];
}

/** 自定义壁纸的值形如 custom:<文件名>。 */
export const CUSTOM_PREFIX = 'custom:';

export function isCustomWallpaper(value: string): boolean {
  return value.startsWith(CUSTOM_PREFIX);
}
