import { useState } from "react";

// 标签页右键菜单
export function useTabContextMenu(
  defaultTabs: { key: string }[],
  onClose: (key: string) => void,
  onBatchClose: (keys: string[]) => void,
  // 局部刷新当前标签页
  onRefresh: (tabKey: string) => void,
) {
  const [menuVisible, setMenuVisible] = useState(false);
  const [menuPosition, setMenuPosition] = useState({ x: 0, y: 0 });
  const [currentTabKey, setCurrentTabKey] = useState("");

  const showContextMenu = (e: React.MouseEvent, tabKey: string) => {
    e.preventDefault();
    setMenuPosition({ x: e.clientX, y: e.clientY });
    setCurrentTabKey(tabKey);
    setMenuVisible(true);
  };

  const handleMenuClick = (key: string, allTabs: { key: string }[]) => {
    switch (key) {
      // 只刷新右键的那个标签页对应的页面
      case "refresh":
        onRefresh(currentTabKey);
        break;
      case "closeCurrent":
        // 固定标签不可关
        if (!defaultTabs.some((t) => t.key === currentTabKey)) {
          onClose(currentTabKey);
        }
        break;
      case "closeOther": {
        // 只留固定标签和当前右键的标签
        const keysToKeep = defaultTabs.map((tab) => tab.key).concat(currentTabKey);
        const keysToRemove = allTabs.map((tab) => tab.key).filter((k) => !keysToKeep.includes(k));
        onBatchClose(keysToRemove);
        break;
      }
      case "closeAll": {
        const allKeys = allTabs.map((tab) => tab.key).filter((k) => !defaultTabs.some((dt) => dt.key === k));
        onBatchClose(allKeys);
        break;
      }
    }
    setMenuVisible(false);
  };

  const hideMenu = () => {
    if (menuVisible) setMenuVisible(false);
  };

  return {
    menuVisible,
    menuPosition,
    currentTabKey,
    showContextMenu,
    handleMenuClick,
    hideMenu,
  };
}
