import { Button, Card, Descriptions, Form, Input, Modal, message } from "antd";
import { KeyOutlined, LogoutOutlined, SaveOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import authService from "@/api/service/authService";
import { useAuthStore } from "@/stores";
import type { Admin } from "@/types";
import { formatTime } from "@/utils/time";
import "../console.scss";

interface ProfileForm {
  nickName: string;
  realName: string;
  avatar: string;
}

const Account: React.FC = () => {
  const navigate = useNavigate();
  const [messageApi, contextHolder] = message.useMessage();
  const [form] = Form.useForm<ProfileForm>();
  const [saving, setSaving] = useState(false);
  const user = useAuthStore((s) => s.user);
  const setUser = useAuthStore((s) => s.setUser);
  const setLogout = useAuthStore((s) => s.setLogout);

  const load = useCallback(async () => {
    const res = await authService.profile();
    if (res?.code === 200 && res.data) {
      setUser(res.data);
      form.setFieldsValue({
        nickName: res.data.nickName ?? "",
        realName: res.data.realName ?? "",
        avatar: res.data.avatar ?? "",
      });
    }
  }, [form, setUser]);

  useEffect(() => {
    void load();
  }, [load]);

  const onSave = async (values: ProfileForm) => {
    setSaving(true);
    try {
      const res = await authService.updateProfile(values);
      if (res?.code === 200 && res.data) {
        setUser(res.data);
        messageApi.success("资料已保存");
      } else if (res) {
        messageApi.error(res.msg || "保存失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onLogoutAll = () => {
    Modal.confirm({
      title: "退出全部登录",
      content: "所有设备上的登录都会失效，包括当前这一个。确定继续吗？",
      okText: "全部退出",
      okButtonProps: { danger: true },
      cancelText: "取消",
      onOk: async () => {
        await authService.logoutAll().catch(() => {});
        setLogout();
        navigate("/login", { replace: true });
      },
    });
  };

  const shown: Admin = user ?? {
    id: 0,
    userName: "",
    nickName: "",
    realName: "",
    avatar: "",
    status: 1,
    mustChangePwd: false,
    createTime: "",
    lastLoginTime: null,
  };

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <h2>个人中心</h2>
      </div>
      <Card title="基本资料" className="account-card">
        <Descriptions column={1} size="small">
          <Descriptions.Item label="登录名">
            <span className="mono">{shown.userName || "-"}</span>
          </Descriptions.Item>
          <Descriptions.Item label="上次登录">
            {shown.lastLoginTime ? formatTime(shown.lastLoginTime) : "—"}
          </Descriptions.Item>
        </Descriptions>
        <Form
          form={form}
          layout="vertical"
          requiredMark={false}
          onFinish={onSave}
          className="account-form"
        >
          <Form.Item label="昵称" name="nickName" rules={[{ max: 32, message: "昵称最多 32 个字" }]}>
            <Input placeholder="显示在右上角的名字" />
          </Form.Item>
          <Form.Item label="姓名" name="realName" rules={[{ max: 32, message: "姓名最多 32 个字" }]}>
            <Input placeholder="真实姓名" />
          </Form.Item>
          <Form.Item
            label="头像地址"
            name="avatar"
            rules={[{ max: 255, message: "地址太长了" }, { type: "url", message: "请输入完整的 http(s) 地址" }]}
          >
            <Input placeholder="https://…（留空则显示名字首字）" />
          </Form.Item>
          <Button type="primary" htmlType="submit" icon={<SaveOutlined />} loading={saving}>
            保存
          </Button>
        </Form>
      </Card>
      <Card title="安全" className="account-card">
        <div className="account-action">
          <div>
            <div className="account-action-title">修改密码</div>
            <div className="account-action-desc">改完后其它设备上的登录会全部失效。</div>
          </div>
          <Button icon={<KeyOutlined />} onClick={() => navigate("/change-password")}>
            修改密码
          </Button>
        </div>
        <div className="account-action">
          <div>
            <div className="account-action-title">退出全部登录</div>
            <div className="account-action-desc">怀疑密码泄露时用。所有设备都需要重新登录。</div>
          </div>
          <Button danger icon={<LogoutOutlined />} onClick={onLogoutAll}>
            全部退出
          </Button>
        </div>
      </Card>
    </div>
  );
};

export default Account;
