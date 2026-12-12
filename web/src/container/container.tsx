import "./container.scss";
import { Dropdown, Layout, Menu, Spin, type MenuProps } from "antd";
import {
  AuditOutlined,
  DashboardOutlined,
  DatabaseOutlined,
  FileSearchOutlined,
  KeyOutlined,
  LogoutOutlined,
  MenuFoldOutlined,
  MenuUnfoldOutlined,
  MoonOutlined,
  SunOutlined,
  TeamOutlined,
  UsergroupAddOutlined,
} from "@ant-design/icons";
import { Outlet, useLocation, useNavigate } from "react-router-dom";
import { Suspense, useEffect, useState } from "react";
import authService from "@/api/service/authService";
import AvatarBar from "@/components/AvatarBar";
import TagsBar from "@/components/TagsBar";
import UploadPanel from "@/components/UploadPanel";
import { useTabContextMenu } from "@/hooks/useTabContextMenu";
import { useTheme } from "@/hooks/useTheme";
import { useAuthStore } from "@/stores";
import { isSuperAdmin } from "@/utils/perm";

const { Header, Sider, Content } = Layout;

interface TabItem {
  key: string;
  label: string;
  closable?: boolean;
}

// 左侧菜单。用户管理和用户组只有超级管理员才显示，其余按登录身份显示
const NAV: { key: string; label: string; icon: React.ReactNode; superOnly?: boolean }[] = [
  { key: "/overview", label: "概览", icon: <DashboardOutlined /> },
  { key: "/buckets", label: "存储桶", icon: <DatabaseOutlined /> },
  { key: "/keys", label: "访问密钥", icon: <KeyOutlined /> },
  { key: "/users", label: "用户管理", icon: <TeamOutlined />, superOnly: true },
  { key: "/groups", label: "用户组", icon: <UsergroupAddOutlined />, superOnly: true },
  { key: "/logins", label: "登录记录", icon: <FileSearchOutlined /> },
  { key: "/ops", label: "操作记录", icon: <AuditOutlined /> },
];

const HOME_TAB: TabItem = { key: "/overview", label: "概览", closable: false };

// 路径 → 标签标题；不认识的路径不开标签
function titleOf(pathname: string): string | undefined {
  if (pathname === HOME_TAB.key) return HOME_TAB.label;
  if (pathname === "/change-password") return "修改密码";
  const nav = NAV.find((n) => n.key === pathname);
  if (nav) return nav.label;
  const bucket = /^\/buckets\/([^/]+)$/.exec(pathname);
  if (bucket) return `桶 ${decodeURIComponent(bucket[1])}`;
  return undefined;
}

const Container: React.FC = () => {
  const navigate = useNavigate();
  const { pathname } = useLocation();
  const { isDark, setTheme } = useTheme();
  const user = useAuthStore((s) => s.user);
  const setUser = useAuthStore((s) => s.setUser);
  const setLogout = useAuthStore((s) => s.setLogout);
  const [collapsed, setCollapsed] = useState(false);
  const [refreshKey, setRefreshKey] = useState(0);
  const [tabs, setTabs] = useState<TabItem[]>([HOME_TAB]);
  const superUser = isSuperAdmin(user);

  // 进到一个新页面就开一个标签；同一个桶页面只开一个标签，桶内换目录不增加
  useEffect(() => {
    const label = titleOf(pathname);
    if (!label) return;
    setTabs((prev) => (prev.some((t) => t.key === pathname) ? prev : [...prev, { key: pathname, label }]));
  }, [pathname]);

  // 刷新页面后登录态还在，但用户资料可能还没拿过
  useEffect(() => {
    if (!user) {
      authService.profile().then((res) => {
        if (res?.code === 200 && res.data) setUser(res.data);
      });
    }
  }, [user, setUser]);

  // 关一批标签；当前页在其中就退到最后一个标签（至少会剩首页）
  const closeTabs = (keys: string[]) => {
    setTabs((prev) => {
      const next = prev.filter((t) => !keys.includes(t.key));
      if (keys.includes(pathname)) {
        navigate(next.length ? next[next.length - 1].key : HOME_TAB.key);
      }
      return next;
    });
  };

  const { menuVisible, menuPosition, showContextMenu, handleMenuClick, hideMenu } = useTabContextMenu(
    [HOME_TAB],
    (key) => closeTabs([key]),
    closeTabs,
    // 右键的标签不是当前页就先切过去（路由切换本身会重挂载），否则改 key 重挂载当前页
    (tabKey) => {
      if (tabKey !== pathname) {
        navigate(tabKey);
      } else {
        setRefreshKey((k) => k + 1);
      }
    },
  );

  // 点击任意处收起右键菜单
  useEffect(() => {
    document.addEventListener("click", hideMenu);
    return () => document.removeEventListener("click", hideMenu);
  }, [hideMenu]);

  const onMenuClick: MenuProps["onClick"] = (e) => navigate(e.key);

  const onLogout = async () => {
    // 服务端没收到也没关系，本地登录态照常清掉
    await authService.logout().catch(() => {});
    setLogout();
    navigate("/login", { replace: true });
  };

  const menuItems: MenuProps["items"] = NAV.filter((n) => !n.superOnly || superUser).map((n) => ({
    key: n.key,
    icon: n.icon,
    label: n.label,
  }));
  // 桶页面在菜单上归属「存储桶」
  const selectedKey = pathname.startsWith("/buckets/") ? "/buckets" : pathname;
  const displayName = user?.userName || "用户";

  return (
    <Layout className="container-layout">
      <Header className="container-header">
        <div className="header-left" style={{ display: "flex", alignItems: "center", gap: 8 }}>
          <img src="/logo.svg" alt="arkos" style={{ width: 26, height: 26, borderRadius: 6 }} />
          <span className="logo-text">arkos 控制台</span>
        </div>
        <div className="header-right">
          {/* 主题切换：深空深色 / 云白浅色 */}
          <button
            className="theme-toggle"
            title={isDark ? "切换到浅色" : "切换到深色"}
            onClick={() => setTheme(isDark ? "light" : "dark")}
          >
            {isDark ? <SunOutlined /> : <MoonOutlined />}
          </button>
          <Dropdown
            trigger={["click"]}
            placement="bottom"
            menu={{
              items: [
                {
                  key: "change-password",
                  icon: <KeyOutlined />,
                  label: "修改密码",
                  onClick: () => navigate("/change-password"),
                },
                { type: "divider" },
                { key: "logout", icon: <LogoutOutlined />, label: "退出登录", onClick: onLogout },
              ],
            }}
          >
            <div className="header-user">
              <AvatarBar name={displayName} />
              <span>{displayName}</span>
            </div>
          </Dropdown>
        </div>
      </Header>
      <Layout>
        <Sider
          className="container-sider"
          theme={isDark ? "dark" : "light"}
          collapsible
          collapsed={collapsed}
          onCollapse={setCollapsed}
          width={200}
          trigger={collapsed ? <MenuUnfoldOutlined /> : <MenuFoldOutlined />}
        >
          <Menu
            theme={isDark ? "dark" : "light"}
            mode="inline"
            selectedKeys={[selectedKey]}
            items={menuItems}
            onClick={onMenuClick}
          />
        </Sider>
        <Content className="container-content">
          <div className="tab-header">
            <TagsBar
              tabs={tabs}
              activeKey={pathname}
              onChange={(key) => navigate(key)}
              onEdit={(target, action) => {
                if (action === "remove") closeTabs([String(target)]);
              }}
              showContextMenu={showContextMenu}
              menuVisible={menuVisible}
              menuPosition={menuPosition}
              onMenuClick={(info) => handleMenuClick(info.key, tabs)}
            />
          </div>
          <Suspense
            fallback={
              <div style={{ padding: 48, textAlign: "center" }}>
                <Spin />
              </div>
            }
          >
            <Outlet key={`${pathname}-${refreshKey}`} />
          </Suspense>
        </Content>
      </Layout>
      {/* 上传任务在所有页面都看得见：换目录、换桶不影响正在传的文件 */}
      <UploadPanel />
    </Layout>
  );
};

export default Container;
