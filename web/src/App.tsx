import { App as AntdApp, ConfigProvider, theme as antdTheme } from "antd";
import zhCN from "antd/locale/zh_CN";
import { RouterProvider } from "react-router-dom";
import router from "./router";
import { ThemeProvider, useThemeContext } from "./contexts/ThemeContext";

// Ant Design 主题配置，随全局亮/暗主题切换。
function ThemedApp() {
  const { isDark } = useThemeContext();

  return (
    <ConfigProvider
      locale={zhCN}
      theme={{
        algorithm: isDark ? antdTheme.darkAlgorithm : antdTheme.defaultAlgorithm,
        token: isDark
          ? {
              colorPrimary: "#3b82f6",
              borderRadius: 6,
              colorBgContainer: "#181b20",
              colorBgElevated: "#1f2329",
              colorBgLayout: "#111317",
              colorBorder: "#2b303a",
              colorBorderSecondary: "#232730",
              colorText: "#e5e7eb",
              colorTextSecondary: "#9ca3af",
            }
          : {
              colorPrimary: "#2563eb",
              borderRadius: 6,
              colorBgContainer: "#ffffff",
              colorBgLayout: "#f7f8fa",
              colorBorder: "#e5e7eb",
              colorBorderSecondary: "#f0f1f3",
              colorText: "#1f2937",
              colorTextSecondary: "#6b7280",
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
    <ThemeProvider>
      <ThemedApp />
    </ThemeProvider>
  );
}

export default App;
