// 个人中心：展示当前登录账号与最近登录时间，以及修改密码和退出所有设备。
import { Button, Card, Descriptions, Form, Input, message, Popconfirm, Space, Tag } from "antd";
import { KeyOutlined, LogoutOutlined } from "@ant-design/icons";
import { useState } from "react";
import { useNavigate } from "react-router-dom";
import authService from "@/api/service/authService";
import { useAuthStore } from "@/stores";
import { isSuperAdmin } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";

interface PwdForm {
  oldPassword: string;
  newPassword: string;
  confirmPassword: string;
}

const Account: React.FC = () => {
  const [messageApi, contextHolder] = message.useMessage();
  const [form] = Form.useForm<PwdForm>();
  const [saving, setSaving] = useState(false);
  const [loggingOutAll, setLoggingOutAll] = useState(false);
  const user = useAuthStore((s) => s.user);
  const setSession = useAuthStore((s) => s.setSession);
  const setLogout = useAuthStore((s) => s.setLogout);
  const navigate = useNavigate();

  const onChangePassword = async (values: PwdForm) => {
    setSaving(true);
    try {
      const res = await authService.changePassword({
        oldPassword: values.oldPassword,
        newPassword: values.newPassword,
      });
      if (res?.code === 200 && res.data) {
        setSession(res.data);
        form.resetFields();
        messageApi.success("密码已修改，其他设备上的登录已全部失效");
      } else if (res) {
        messageApi.error(res.msg || "修改密码失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onLogoutAll = async () => {
    setLoggingOutAll(true);
    try {
      const res = await authService.logoutAll();
      if (res?.code === 200) {
        setLogout();
        navigate("/login", { replace: true });
      } else if (res) {
        messageApi.error(res.msg || "操作失败");
      }
    } finally {
      setLoggingOutAll(false);
    }
  };

  const superUser = isSuperAdmin(user);

  return (
    <div className="console-page" style={{ maxWidth: 720 }}>
      {contextHolder}
      <div className="page-head">
        <div>
          <h2 className="page-title">个人中心</h2>
          <p className="page-sub">查看当前账号登录状态，或修改登录密码。</p>
        </div>
      </div>

      <Card className="console-card" title="账号信息" style={{ marginBottom: 16 }}>
        <Descriptions column={1} size="middle" labelStyle={{ width: 120 }}>
          <Descriptions.Item label="登录名">
            <span className="mono">{user?.userName || "—"}</span>
          </Descriptions.Item>
          <Descriptions.Item label="角色">
            <Tag color={superUser ? "gold" : "blue"}>{superUser ? "超级管理员" : "普通用户"}</Tag>
          </Descriptions.Item>
          <Descriptions.Item label="最近登录时间">
            {user?.lastLoginTime ? formatTime(user.lastLoginTime) : "—"}
          </Descriptions.Item>
          <Descriptions.Item label="创建时间">
            {user?.createTime ? formatTime(user.createTime) : "—"}
          </Descriptions.Item>
        </Descriptions>
      </Card>

      <Card className="console-card" title="修改密码">
        <Form form={form} layout="vertical" requiredMark={false} onFinish={onChangePassword} style={{ maxWidth: 420 }}>
          <Form.Item
            label="当前密码"
            name="oldPassword"
            rules={[{ required: true, message: "请输入当前密码" }]}
          >
            <Input.Password autoComplete="current-password" />
          </Form.Item>
          <Form.Item
            label="新密码"
            name="newPassword"
            rules={[
              { required: true, message: "请输入新密码" },
              { min: 8, message: "密码至少 8 位" },
            ]}
          >
            <Input.Password autoComplete="new-password" placeholder="至少 8 位字符" />
          </Form.Item>
          <Form.Item
            label="确认新密码"
            name="confirmPassword"
            dependencies={["newPassword"]}
            rules={[
              { required: true, message: "请再次输入新密码" },
              ({ getFieldValue }) => ({
                validator(_, value) {
                  if (!value || getFieldValue("newPassword") === value) return Promise.resolve();
                  return Promise.reject(new Error("两次输入的新密码不一致"));
                },
              }),
            ]}
          >
            <Input.Password autoComplete="new-password" />
          </Form.Item>
          <Space>
            <Button type="primary" htmlType="submit" icon={<KeyOutlined />} loading={saving}>
              保存新密码
            </Button>
            <Popconfirm
              title="确定让所有设备退出登录？"
              description="当前浏览器也会立即退出，需要重新输入密码登录。"
              okText="全部退出"
              cancelText="取消"
              onConfirm={onLogoutAll}
            >
              <Button danger icon={<LogoutOutlined />} loading={loggingOutAll}>
                退出所有设备
              </Button>
            </Popconfirm>
          </Space>
        </Form>
      </Card>
    </div>
  );
};

export default Account;
