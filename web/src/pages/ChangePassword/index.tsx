import { Button, Card, Form, Input, message } from "antd";
import { ArrowLeftOutlined, LockOutlined } from "@ant-design/icons";
import { useState } from "react";
import { useLocation, useNavigate } from "react-router-dom";
import authService from "@/api/service/authService";
import { useAuthStore } from "@/stores";
import "../console.scss";
import { useI18n } from "@/contexts/I18nContext";

const ChangePassword: React.FC = () => {
  const { t } = useI18n();
  const navigate = useNavigate();
  const location = useLocation();
  const [messageApi, contextHolder] = message.useMessage();
  const [loading, setLoading] = useState(false);
  const user = useAuthStore((s) => s.user);
  const setSession = useAuthStore((s) => s.setSession);

  // 强制改密：首次登录、被重置密码，或登录态里带着 mustChangePwd
  const forced = Boolean((location.state as { forced?: boolean } | null)?.forced) || !!user?.mustChangePwd;

  const onFinish = async (values: { oldPassword: string; newPassword: string }) => {
    setLoading(true);
    try {
      const res = await authService.changePassword({
        oldPassword: values.oldPassword,
        newPassword: values.newPassword,
      });
      if (res?.code === 200 && res.data?.accessToken) {
        // 改完密码服务端会发一套新会话，旧的全部作废
        setSession(res.data);
        messageApi.success(t("密码已修改"));
        navigate("/overview", { replace: true });
      } else if (res) {
        messageApi.error(res.msg || t("修改失败"));
      }
    } catch {
      // 已由 axios 拦截器统一提示
    } finally {
      setLoading(false);
    }
  };

  return (
    <div className="standalone-page">
      <Card className="standalone-card">
        {contextHolder}
        <div className="standalone-brand">
          <span className="standalone-mark">A</span>
          <span className="standalone-name">{t("arkos 控制台")}</span>
        </div>
        <h2 className="standalone-title">{t("修改密码")}</h2>
        {forced ? (
          <p className="standalone-tip">
            {t("这是首次登录，或者密码刚被重置。设置一个新密码后才能继续使用控制台。")}</p>
        ) : (
          <p className="standalone-tip">{t("修改成功后，其它设备上的登录会全部失效，需要重新登录。")}</p>
        )}
        <Form onFinish={onFinish} autoComplete="off" layout="vertical" requiredMark={false}>
          <Form.Item
            label={t("当前密码")}
            name="oldPassword"
            rules={[{ required: true, message: t("请输入当前密码") }]}
          >
            <Input.Password prefix={<LockOutlined />} autoComplete="current-password" />
          </Form.Item>
          <Form.Item
            label={t("新密码")}
            name="newPassword"
            rules={[
              { required: true, message: t("请输入新密码") },
              { min: 8, message: t("新密码至少 8 位") },
            ]}
          >
            <Input.Password prefix={<LockOutlined />} autoComplete="new-password" />
          </Form.Item>
          <Form.Item
            label={t("再输一次新密码")}
            name="confirmPassword"
            dependencies={["newPassword"]}
            rules={[
              { required: true, message: t("请再输入一次新密码") },
              ({ getFieldValue }) => ({
                validator(_, value) {
                  if (!value || getFieldValue("newPassword") === value) return Promise.resolve();
                  return Promise.reject(new Error(t("两次输入的新密码不一致")));
                },
              }),
            ]}
          >
            <Input.Password prefix={<LockOutlined />} autoComplete="new-password" />
          </Form.Item>
          <Button type="primary" htmlType="submit" loading={loading} block>
            {t("保存新密码")}</Button>
          {!forced && (
            <Button
              type="text"
              icon={<ArrowLeftOutlined />}
              className="standalone-back"
              onClick={() => navigate(-1)}
            >
              {t("返回")}</Button>
          )}
        </Form>
      </Card>
    </div>
  );
};

export default ChangePassword;
