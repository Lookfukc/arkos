import { createContext, useContext, useState, useEffect, type ReactNode } from 'react';

type ThemeMode = 'light' | 'dark' | 'auto';

interface ThemeContextType {
  theme: ThemeMode;
  setTheme: (theme: ThemeMode) => void;
  isDark: boolean;
}

const ThemeContext = createContext<ThemeContextType | undefined>(undefined);

export const ThemeProvider = ({ children }: { children: ReactNode }) => {
  // 从 localStorage 读取保存的主题设置 默认深色（深空主题是主视觉）
  const [theme, setThemeState] = useState<ThemeMode>(() => {
    return (localStorage.getItem('theme') as ThemeMode) || 'light';
  });

  // 监听系统主题偏好
  const getSystemTheme = () => {
    if (window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches) {
      return 'dark';
    }
    return 'light';
  };

  // 应用主题到页面
  useEffect(() => {
    const applyTheme = () => {
      const root = document.documentElement;
      let actualTheme: string;

      if (theme === 'auto') {
        actualTheme = getSystemTheme();
      } else {
        actualTheme = theme;
      }

      // 移除旧的主题类
      root.classList.remove('light-theme', 'dark-theme');
      // 添加新的主题类
      root.classList.add(`${actualTheme}-theme`);

      // 保存到 localStorage
      localStorage.setItem('theme', theme);
    };

    applyTheme();

    // 监听系统主题变化（当设置为跟随系统时）
    const mediaQuery = window.matchMedia('(prefers-color-scheme: dark)');
    const handleChange = () => {
      if (theme === 'auto') {
        applyTheme();
      }
    };

    mediaQuery.addEventListener('change', handleChange);
    return () => mediaQuery.removeEventListener('change', handleChange);
  }, [theme]);

  // 判断当前是否为深色模式
  const isDark = theme === 'dark' || (theme === 'auto' && getSystemTheme() === 'dark');

  // 提供给消费者的 setTheme 方法
  const setTheme = (newTheme: ThemeMode) => {
    setThemeState(newTheme);
  };

  return (
    <ThemeContext.Provider value={{ theme, setTheme, isDark }}>
      {children}
    </ThemeContext.Provider>
  );
};

// 自定义 Hook 用于使用主题 Context
export const useThemeContext = () => {
  const context = useContext(ThemeContext);
  if (context === undefined) {
    throw new Error('useThemeContext must be used within a ThemeProvider');
  }
  return context;
};
