import { lazy } from "react";
import { createBrowserRouter, Navigate } from "react-router-dom";
import AuthRoute from "@/components/AuthRoute";
import SuperRoute from "@/components/SuperRoute";
import Container from "@/container/container";
import Login from "@/pages/Login";
import NotFound from "@/pages/NotFound";

// 页面懒加载，只有打开时才下载对应的那一块
const Overview = lazy(() => import("@/pages/Overview"));
// 报表：按时间段看流量、请求、登录，可以导出
const Reports = lazy(() => import("@/pages/Reports"));
const Buckets = lazy(() => import("@/pages/Buckets"));
// 某个桶里的文件浏览：/buckets/:name
const Browser = lazy(() => import("@/pages/Browser"));
const Keys = lazy(() => import("@/pages/Keys"));
const Users = lazy(() => import("@/pages/Users"));
const Groups = lazy(() => import("@/pages/Groups"));
const Nodes = lazy(() => import("@/pages/Nodes"));
const LoginLogs = lazy(() => import("@/pages/LoginLogs"));
const OpLogs = lazy(() => import("@/pages/OpLogs"));
const ChangePassword = lazy(() => import("@/pages/ChangePassword"));

const router = createBrowserRouter([
  {
    path: "/",
    element: (
      <AuthRoute>
        <Container />
      </AuthRoute>
    ),
    children: [
      { index: true, element: <Navigate to="/overview" replace /> },
      { path: "overview", element: <Overview /> },
      { path: "reports", element: <Reports /> },
      { path: "buckets", element: <Buckets /> },
      { path: "buckets/:name", element: <Browser /> },
      { path: "keys", element: <Keys /> },
      { path: "users", element: <SuperRoute><Users /></SuperRoute> },
      { path: "groups", element: <SuperRoute><Groups /></SuperRoute> },
      { path: "nodes", element: <SuperRoute><Nodes /></SuperRoute> },
      { path: "logins", element: <LoginLogs /> },
      { path: "ops", element: <OpLogs /> },
    ],
  },
  // 改密码要登录之后才能进；被强制改密的人在这里改完再回控制台
  {
    path: "/change-password",
    element: (
      <AuthRoute>
        <ChangePassword />
      </AuthRoute>
    ),
  },
  { path: "/login", element: <Login /> },
  { path: "*", element: <NotFound /> },
]);

export default router;
