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
import { Suspense, useMemo, useState } from "react";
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

  const menuItems = useMemo<MenuProps["items"]>(() => {
    const items: { key: string; label: string; icon: React.ReactNode; superOnly?: boolean }[] = [
      { key: "/overview", label: t("nav.overview"), icon: <DashboardOutlined /> },
      { key: "/buckets", label: t("nav.buckets"), icon: <DatabaseOutlined /> },
      { key: "/keys", label: t("nav.keys"), icon: <KeyOutlined /> },
      { key: "/groups", label: t("nav.groups"), icon: <UsergroupAddOutlined />, superOnly: true },
      { key: "/users", label: t("nav.users"), icon: <TeamOutlined />, superOnly: true },
      { key: "/login-logs", label: t("nav.loginLogs"), icon: <AuditOutlined /> },
      { key: "/op-logs", label: t("nav.opLogs"), icon: <FileSearchOutlined /> },
    ];
    return items
      .filter((n) => !n.superOnly || superUser)
      .map((n) => ({ key: n.key, icon: n.icon, label: n.label }));
  }, [superUser, t]);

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
        <Content className="container-content">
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
