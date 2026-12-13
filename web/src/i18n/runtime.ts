import dayjs from "dayjs";
import "dayjs/locale/en";
import { messages, type Locale } from "./messages";

export type { Locale };

const STORAGE_KEY = "arkos_locale";

function readInitialLocale(): Locale {
  try {
    const saved = window.localStorage.getItem(STORAGE_KEY);
    if (saved === "en-US" || saved === "zh-CN") return saved;
  } catch {
    // 忽略受限环境下的 localStorage 异常
  }
  return "zh-CN";
}

function applyDayjsLocale(locale: Locale): void {
  dayjs.locale(locale === "en-US" ? "en" : "zh-cn");
}

/** 浏览器标签页标题和 <html lang> 跟着界面语言走 */
function applyDocumentLocale(locale: Locale): void {
  document.title = locale === "en-US" ? "arkos Console" : "arkos 控制台";
  document.documentElement.lang = locale;
}

// 语言状态放在 React 之外：axios 拦截器、工具函数、zustand store 这些拿不到 hook 的地方也能取到当前语言的文案。
let current: Locale = readInitialLocale();
applyDayjsLocale(current);
applyDocumentLocale(current);
const listeners = new Set<(locale: Locale) => void>();

/** 当前语言 */
export function getLocale(): Locale {
  return current;
}

/** 切换语言并持久化。React 侧通过 useI18n() 订阅，组件外直接调这个 */
export function setLocale(next: Locale): void {
  if (next === current) return;
  current = next;
  applyDayjsLocale(next);
  applyDocumentLocale(next);
  try {
    window.localStorage.setItem(STORAGE_KEY, next);
  } catch {
    // 忽略存储异常
  }
  listeners.forEach((fn) => fn(next));
}

export function subscribeLocale(listener: (locale: Locale) => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** 取文案里第一个占位符对应的数字；不是数字就返回 NaN（按复数处理） */
function firstCount(form: string, params: Record<string, unknown>): number {
  const name = form.match(/\{(\w+)\}/)?.[1];
  if (!name) return NaN;
  const value = params[name];
  if (typeof value === "number") return value;
  return typeof value === "string" && value.trim() !== "" ? Number(value) : NaN;
}

/**
 * 取文案。查不到当前语言的条目就退回中文表，再查不到就把 key 本身显示出来——
 * 所以中文原文可以直接当 key 用（中文环境零配置，英文表里登记一行即可）。
 * 文案里的 {name} 会被 params 里的同名参数替换，数字按当前语言的习惯加千分位。
 * 英文有单复数：译文写成「单数 | 复数」（中间一个竖线），按第一个占位符的数字是不是 1 来选。
 */
export function translate(locale: Locale, key: string, params?: Record<string, unknown>): string {
  let text = messages[locale]?.[key] ?? messages["zh-CN"][key] ?? key;
  if (!params) return text;
  const bar = text.indexOf(" | ");
  if (bar >= 0) {
    const one = text.slice(0, bar);
    text = firstCount(one, params) === 1 ? one : text.slice(bar + 3);
  }
  return text.replace(/\{(\w+)\}/g, (raw, name: string) => {
    const value = params[name];
    if (value === undefined || value === null) return "";
    return typeof value === "number" ? value.toLocaleString(locale) : String(value);
  });
}

/**
 * 组件外用的取文案函数（api/helper.ts、utils/*、模块级校验函数等）。
 * 它只反映「调用那一刻」的语言，不会触发重渲染；组件里请用 useI18n().t。
 */
export function t(key: string, params?: Record<string, unknown>): string {
  return translate(current, key, params);
}
