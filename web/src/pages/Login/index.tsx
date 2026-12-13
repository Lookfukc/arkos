import { Button, Form, Input, message } from "antd";
import { LockOutlined, UserOutlined } from "@ant-design/icons";
import "./index.scss";
import { Navigate, useLocation, useNavigate } from "react-router-dom";
import { useState } from "react";
import authService from "@/api/service/authService";
import { useAuthStore } from "@/stores";
import ParticleNet from "@/components/ParticleNet";
import Starfield from "@/components/Starfield";
import { useQuery } from "@/hooks/useQuery";
import { useI18n } from "@/contexts/I18nContext";

const Login: React.FC = () => {
  const { t } = useI18n();
  const navigate = useNavigate();
  const location = useLocation();
  const query = useQuery();
  const [messageApi, contextHolder] = message.useMessage();
  const [loading, setLoading] = useState(false);
  const accessToken = useAuthStore((s) => s.accessToken);
  const setSession = useAuthStore((s) => s.setSession);

  // 登录后回到原来的页面：AuthRoute 带的是 state，请求层跳过来的是 ?redirect=。
  // 只认站内路径，别的地方传来的地址一律不去。
  const back = (location.state as { from?: string } | null)?.from || query.get("redirect") || "";
  const redirect = back.startsWith("/") && !back.startsWith("//") ? back : "/overview";

  const onFinish = async (values: { username: string; password: string }) => {
    setLoading(true);
    try {
      const res = await authService.login(values);
      if (res?.code === 200 && res.data?.accessToken) {
        setSession(res.data);
        messageApi.success(t("登录成功"));
        // mustChangePwd 为 true 说明是首登或被重置密码，跳改密页并带上强制标记
        if (res.data.mustChangePwd) {
          navigate("/change-password", { state: { forced: true } });
        } else {
          navigate(redirect, { replace: true });
        }
      } else if (res) {
        messageApi.error(res.msg || t("登录失败"));
      }
    } catch {
      // 已由 axios 拦截器统一提示
    } finally {
      setLoading(false);
    }
  };

  // 已经登录的再打开登录页，直接进控制台
  if (accessToken) return <Navigate to="/overview" replace />;

  return (
    <div className="login-page">
      {/* 浩瀚星空底：微星 + 流星 */}
      <Starfield />
      <div className="login-aurora">
        <span className="aurora a1" />
        <span className="aurora a2" />
      </div>
      {/* 太阳：左上暖金色恒星 */}
      <div className="login-sun">
        <span className="sun-core" />
        <span className="sun-halo" />
        <span className="sun-flare f1" />
        <span className="sun-flare f2" />
      </div>
      {/* 星球：地球（旋转大陆）+ 月亮 */}
      <div className="login-planet">
        <span className="planet-main">
          <span className="planet-land" />
          <span className="planet-night" />
        </span>
        <span className="planet-atmo" />
        <span className="planet-shine" />
        <span className="planet-moon" />
      </div>
      <span className="star s1" />
      <span className="star s2" />
      <span className="star s3" />
      <span className="star s4" />
      <span className="star s5" />
      <ParticleNet maxPoints={90} />
      <div className="login-grid" />

      <main className="login-main">
        <div className="login-brand anim anim-1">
          <img
            src="/logo.svg"
            alt="arkos"
            style={{ width: 52, height: 52, borderRadius: 12, boxShadow: "0 8px 24px rgba(14, 165, 233, 0.35)" }}
          />
          <span className="brand-name">{t("arkos 控制台")}</span>
        </div>

        <div className="login-card anim anim-2">
          {contextHolder}
          <Form onFinish={onFinish} autoComplete="off" size="large">
            <Form.Item
              className="field-1"
              name="username"
              rules={[{ required: true, message: t("请输入登录名") }]}
            >
              <Input prefix={<UserOutlined />} placeholder={t("登录名")} autoComplete="username" />
            </Form.Item>
            <Form.Item
              className="field-2"
              name="password"
              rules={[{ required: true, message: t("请输入密码") }]}
            >
              <Input.Password
                prefix={<LockOutlined />}
                placeholder={t("密码")}
                autoComplete="current-password"
              />
            </Form.Item>
            <Form.Item className="field-3">
              <Button type="primary" htmlType="submit" loading={loading} block>
                {t("登 录")}</Button>
            </Form.Item>
          </Form>
        </div>
      </main>
    </div>
  );
};

export default Login;
