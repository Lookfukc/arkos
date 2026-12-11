import { useThemeContext } from '@/contexts/ThemeContext';

// 便捷 Hook，保持向后兼容
export const useTheme = () => {
  const { theme, setTheme, isDark } = useThemeContext();
  return { theme, setTheme, isDark };
};
