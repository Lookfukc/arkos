import { createContext, useCallback, useContext, useMemo, useSyncExternalStore } from "react";
import type { Locale } from "@/i18n/messages";
import { getLocale, setLocale as setRuntimeLocale, subscribeLocale, translate } from "@/i18n/runtime";

interface I18nContextValue {
  locale: Locale;
  setLocale: (next: Locale) => void;
  toggleLocale: () => void;
  /** 取文案；params 用来填文案里的 {name} 占位。t 的身份随语言变化，useMemo/useCallback 里用到它记得写进依赖 */
  t: (key: string, params?: Record<string, unknown>) => string;
}

const I18nContext = createContext<I18nContextValue>({
  locale: "zh-CN",
  setLocale: () => {},
  toggleLocale: () => {},
  t: (key) => key,
});

export const I18nProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const locale = useSyncExternalStore(subscribeLocale, getLocale, getLocale);

  const setLocale = useCallback((next: Locale) => {
    setRuntimeLocale(next);
  }, []);

  const toggleLocale = useCallback(() => {
    setRuntimeLocale(locale === "zh-CN" ? "en-US" : "zh-CN");
  }, [locale]);

  const t = useCallback(
    (key: string, params?: Record<string, unknown>) => translate(locale, key, params),
    [locale],
  );

  const value = useMemo(
    () => ({ locale, setLocale, toggleLocale, t }),
    [locale, setLocale, toggleLocale, t],
  );

  return <I18nContext.Provider value={value}>{children}</I18nContext.Provider>;
};

export function useI18n() {
  return useContext(I18nContext);
}
