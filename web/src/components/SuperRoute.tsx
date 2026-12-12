import type { ReactNode } from "react";
import { Navigate } from "react-router-dom";
import { useAuthStore } from "@/stores";
import { isSuperAdmin } from "@/utils/perm";

interface Props {
  children: ReactNode;
}

// 只有超级管理员能进的页面（用户管理、用户组）。
// 普通用户直接敲地址进来就送回概览；后端的接口同样会回 403，这里只是不让页面白跑一趟。
const SuperRoute: React.FC<Props> = ({ children }) => {
  const user = useAuthStore((s) => s.user);
  if (!isSuperAdmin(user)) return <Navigate to="/overview" replace />;
  return <>{children}</>;
};

export default SuperRoute;
