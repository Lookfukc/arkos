import type { ReactNode } from "react";
import { Navigate, useLocation } from "react-router-dom";
import { useAuthStore } from "@/stores";

interface Props {
  children: ReactNode;
}

// 没登录的去登录页（记住原来要去的页面，登录后跳回来）；
// 被要求改密码的（首次登录或被重置密码）只能去改密码页。
const AuthRoute: React.FC<Props> = ({ children }) => {
  const token = useAuthStore((s) => s.accessToken);
  const mustChangePwd = useAuthStore((s) => s.user?.mustChangePwd ?? false);
  const { pathname, search } = useLocation();

  if (!token) return <Navigate to="/login" replace state={{ from: pathname + search }} />;
  if (mustChangePwd && pathname !== "/change-password") {
    return <Navigate to="/change-password" state={{ forced: true }} replace />;
  }
  return <>{children}</>;
};

export default AuthRoute;
