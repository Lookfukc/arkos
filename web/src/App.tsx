import { App as AntdApp, ConfigProvider, theme as antdTheme } from "antd";
import enUS from "antd/locale/en_US";
import zhCN from "antd/locale/zh_CN";
import { RouterProvider } from "react-router-dom";
import router from "./router";
import { I18nProvider, useI18n } from "./contexts/I18nContext";
import { ThemeProvider, useThemeContext } from "./contexts/ThemeContext";

// Ant Design 主题与语言配置，随全局主题和语言自动切换。
function ThemedApp() {
  const { isDark } = useThemeContext();
  const { locale } = useI18n();

  return (
    <ConfigProvider
      locale={locale === "en-US" ? enUS : zhCN}
      theme={{
        algorithm: isDark ? antdTheme.darkAlgorithm : antdTheme.defaultAlgorithm,
        token: isDark
          ? {
              colorPrimary: "#3b82f6",
              borderRadius: 6,
              colorBgContainer: "#111215",
              colorBgElevated: "#18191e",
              colorBgLayout: "#09090b",
              colorBorder: "#27272a",
              colorBorderSecondary: "#1f1f23",
              colorText: "#f4f4f5",
              colorTextSecondary: "#a1a1aa",
            }
          : {
              colorPrimary: "#2563eb",
              borderRadius: 6,
              colorBgContainer: "#ffffff",
              colorBgLayout: "#f8f9fb",
              colorBorder: "#e4e7ec",
              colorBorderSecondary: "#f0f2f5",
              colorText: "#101828",
              colorTextSecondary: "#667085",
            },
      }}
    >
      <AntdApp>
        <RouterProvider router={router} />
      </AntdApp>
    </ConfigProvider>
  );
}

function App() {
  return (
    <I18nProvider>
      <ThemeProvider>
        <ThemedApp />
      </ThemeProvider>
    </I18nProvider>
  );
}

export default App;
