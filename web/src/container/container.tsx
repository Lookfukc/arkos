import "./container.scss";
import { Dropdown, Layout, Menu, Spin, type MenuProps } from "antd";
import {
  AuditOutlined,
  DashboardOutlined,
  DatabaseOutlined,
  FileSearchOutlined,
  KeyOutlined,
  LineChartOutlined,
  LogoutOutlined,
  MenuFoldOutlined,
  MenuUnfoldOutlined,
  MoonOutlined,
  SunOutlined,
  TeamOutlined,
  ClusterOutlined,
  UsergroupAddOutlined,
} from "@ant-design/icons";
import { Outlet, useLocation, useNavigate } from "react-router-dom";
import { Suspense, useEffect, useMemo, useRef, useState } from "react";
import authService from "@/api/service/authService";
import AvatarBar from "@/components/AvatarBar";
import UploadPanel from "@/components/UploadPanel";
import { useI18n } from "@/contexts/I18nContext";
import { useTheme } from "@/hooks/useTheme";
import { useAuthStore } from "@/stores";
import { isSuperAdmin } from "@/utils/perm";

const { Header, Sider, Content } = Layout;

const Container: React.FC = () => {
  const { pathname } = useLocation();
  const navigate = useNavigate();
  const { isDark, setTheme } = useTheme();
  const { locale, toggleLocale, t } = useI18n();
  const user = useAuthStore((s) => s.user);
  const setLogout = useAuthStore((s) => s.setLogout);
  const superUser = isSuperAdmin(user);
  const [collapsed, setCollapsed] = useState(false);
  const contentRef = useRef<HTMLDivElement>(null);

  // 内容区自己滚动，切换页面后把它拉回顶部
  useEffect(() => {
    contentRef.current?.scrollTo({ top: 0 });
  }, [pathname]);

  const menuItems = useMemo<MenuProps["items"]>(() => {
    const items: { key: string; label: string; icon: React.ReactNode; superOnly?: boolean }[] = [
      { key: "/overview", label: t("nav.overview"), icon: <DashboardOutlined /> },
      { key: "/reports", label: t("nav.reports"), icon: <LineChartOutlined /> },
      { key: "/buckets", label: t("nav.buckets"), icon: <DatabaseOutlined /> },
      { key: "/keys", label: t("nav.keys"), icon: <KeyOutlined /> },
      { key: "/groups", label: t("nav.groups"), icon: <UsergroupAddOutlined />, superOnly: true },
      { key: "/users", label: t("nav.users"), icon: <TeamOutlined />, superOnly: true },
      { key: "/nodes", label: t("nav.nodes"), icon: <ClusterOutlined />, superOnly: true },
      { key: "/logins", label: t("nav.loginLogs"), icon: <AuditOutlined /> },
      { key: "/ops", label: t("nav.opLogs"), icon: <FileSearchOutlined /> },
    ];
    return items
      .filter((n) => !n.superOnly || superUser)
      .map((n) => ({ key: n.key, icon: n.icon, label: n.label }));
  }, [superUser, t]);

  // 管理员改了你的授权之后，页面上的按钮要跟着变。后端每次请求都按最新的授权判，这里存的用户信息
  // 却是登录时那一份，所以打开控制台、切回这个标签页时重新拉一次（半分钟内不重复拉）
  useEffect(() => {
    let lastAt = 0;
    const sync = async () => {
      const now = Date.now();
      if (now - lastAt < 30_000) return;
      lastAt = now;
      try {
        const res = await authService.profile(true);
        if (res?.code === 200 && res.data) useAuthStore.getState().setUser(res.data);
      } catch {
        // 拉不到就先用原来的；真正拦越权的是后端
      }
    };
    void sync();
    window.addEventListener("focus", sync);
    document.addEventListener("visibilitychange", sync);
    return () => {
      window.removeEventListener("focus", sync);
      document.removeEventListener("visibilitychange", sync);
    };
  }, []);

  const onMenuClick: MenuProps["onClick"] = (e) => navigate(e.key);

  const onLogout = async () => {
    await authService.logout().catch(() => {});
    setLogout();
    navigate("/login", { replace: true });
  };

  const selectedKey = pathname.startsWith("/buckets/") ? "/buckets" : pathname;
  const displayName = user?.userName || "User";

  return (
    <Layout className="container-layout">
      <Header className="container-header">
        <div className="header-left" onClick={() => navigate("/overview")} style={{ cursor: "pointer" }}>
          <img src="/logo.svg" alt="arkos" style={{ width: 24, height: 24, borderRadius: 6 }} />
          <span className="logo-text">arkos</span>
        </div>
        <div className="header-right">
          <button
            className="header-icon-btn lang-btn"
            title={t("header.switchLang")}
            onClick={toggleLocale}
          >
            {locale === "zh-CN" ? "EN" : "中"}
          </button>
          <button
            className="header-icon-btn"
            title={t("header.switchTheme")}
            onClick={() => setTheme(isDark ? "light" : "dark")}
          >
            {isDark ? <SunOutlined /> : <MoonOutlined />}
          </button>
          <Dropdown
            trigger={["click"]}
            placement="bottomRight"
            menu={{
              items: [
                {
                  key: "change-password",
                  icon: <KeyOutlined />,
                  label: t("header.changePassword"),
                  onClick: () => navigate("/change-password"),
                },
                { type: "divider" },
                { key: "logout", icon: <LogoutOutlined />, label: t("header.logout"), onClick: onLogout },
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
          width={212}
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
        <Content className="container-content" ref={contentRef}>
          <div className="content-inner">
            <Suspense
              fallback={
                <div style={{ padding: 48, textAlign: "center" }}>
                  <Spin />
                </div>
              }
            >
              <Outlet />
            </Suspense>
          </div>
        </Content>
      </Layout>
      <UploadPanel />
    </Layout>
  );
};

export default Container;
