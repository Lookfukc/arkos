import React, { useEffect } from "react";
import { Tabs, Menu, Badge, Button } from "antd";
import { createPortal } from "react-dom";
import { useTheme } from "@/hooks/useTheme";

interface TabBarProps {
  tabs: { key: string; label: React.ReactNode; closable?: boolean }[];
  activeKey: string;
  onChange: (key: string) => void;
  onEdit: (
    targetKey: string | React.MouseEvent | React.KeyboardEvent,
    action: "add" | "remove"
  ) => void;
  showContextMenu: (e: React.MouseEvent, key: string) => void;
  menuVisible: boolean;
  menuPosition: { x: number; y: number };
  onMenuClick: (info: { key: string }) => void;
}

const TabBar: React.FC<TabBarProps> = ({
  tabs,
  activeKey,
  onChange,
  onEdit,
  showContextMenu,
  menuVisible,
  menuPosition,
  onMenuClick,
}) => {
  const { theme } = useTheme();
  const isDark = theme === "dark";
  // 使用 useEffect 来监听 contextmenu 事件
  useEffect(() => {
    const handleContextMenu = (e: MouseEvent) => {
      const target = e.target as HTMLElement;

      // 先判断是不是点在某个标签上
      const tabNode = target.closest(".ant-tabs-tab") as HTMLElement | null;
      if (tabNode) {
        const key = tabNode.getAttribute("data-node-key");
        if (key) {
          e.preventDefault();
          showContextMenu(e as unknown as React.MouseEvent, key);
          return;
        }
      }

      // 再判断是不是点在 header 空白处
      const headerNode = target.closest(".tab-header") as HTMLElement | null;
      if (headerNode) {
        e.preventDefault();
        // 用当前 activeKey 作为菜单作用对象
        showContextMenu(e as unknown as React.MouseEvent, activeKey);
        return;
      }
    };

    document.addEventListener("contextmenu", handleContextMenu);
    return () => {
      document.removeEventListener("contextmenu", handleContextMenu);
    };
  }, [activeKey, showContextMenu]);

  return (
    <>
      <Tabs
        hideAdd
        type="editable-card"
        onChange={onChange}
        activeKey={activeKey}
        onEdit={onEdit}
        items={tabs.map((tab) => ({
          key: tab.key,
          label: tab.label,
          closable: tab.closable !== false,
        }))}
      />
      {menuVisible &&
        createPortal(
          <div
            style={{
              position: "fixed",
              top: menuPosition.y,
              left: menuPosition.x,
              zIndex: 1100,
              background: isDark ? "rgba(10, 21, 38, 0.95)" : "#ffffff",
              border: isDark ? "1px solid rgba(30, 154, 245, 0.3)" : "1px solid rgba(0, 0, 0, 0.08)",
              borderRadius: 8,
              boxShadow: isDark ? "0 8px 24px rgba(2, 8, 20, 0.6)" : "0 6px 16px rgba(0, 0, 0, 0.12)",
              backdropFilter: "blur(12px)",
              overflow: "hidden",
              padding: 4,
            }}
            onClick={(e) => e.stopPropagation()}
          >
            <Menu
              theme={isDark ? "dark" : "light"}
              style={{ background: "transparent", borderInlineEnd: "none" }}
              items={[
                { key: "refresh", label: "刷新" },
                { key: "closeCurrent", label: "关闭当前" },
                { key: "closeOther", label: "关闭其他" },
                { key: "closeAll", label: "关闭全部" },
              ]}
              onClick={onMenuClick}
            />
          </div>,
          document.body
        )}
    </>
  );
};

export default TabBar;
