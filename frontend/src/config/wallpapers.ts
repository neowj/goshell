/**
 * 内置壁纸清单。
 *
 * 新增一张壁纸只需要：把图放进 assets/wallpapers/，然后在下面的数组里加一行。
 * 主程序不认识具体是哪张图，只按 id 查表、把字段拼成 CSS。
 */

import starryLake from '../assets/wallpapers/starry-lake.jpg?url';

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
export const DEFAULT_WALLPAPER_ID = 'star';

// 共 9 项，全部是图片。关掉壁纸由上方的开关负责（background = 'none'），
// 不占用这里的格子，否则数量会跟着状态变。
export const WALLPAPERS: Wallpaper[] = [
  { id: 'star', name: '星夜湖畔', src: starryLake },
  { id: 'sakura', name: '樱色枝头', src: starryLake, position: '88% 16%', scale: 2.4 },
  { id: 'cat', name: '沉睡的猫', src: starryLake, position: '86% 84%', scale: 2.6 },
  { id: 'peak', name: '双峰雪线', src: starryLake, position: '50% 40%', scale: 1.9 },
  { id: 'reflect', name: '湖心倒影', src: starryLake, position: '50% 86%', scale: 1.8 },
  { id: 'mist', name: '雾霭', src: starryLake, position: '22% 28%', scale: 2.1, filter: 'saturate(0.86) brightness(1.06)' },
  { id: 'moon', name: '冷月', src: starryLake, filter: 'saturate(0.72) brightness(0.86)' },
  { id: 'dusk', name: '暮紫', src: starryLake, filter: 'hue-rotate(20deg) saturate(1.18)' },
  { id: 'jade', name: '青碧', src: starryLake, filter: 'hue-rotate(-42deg) saturate(1.05)' },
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
