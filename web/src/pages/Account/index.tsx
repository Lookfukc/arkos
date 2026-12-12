import { Button, Card, Descriptions, Modal, Tag } from "antd";
import { KeyOutlined, LogoutOutlined } from "@ant-design/icons";
import { useCallback, useEffect } from "react";
import { useNavigate } from "react-router-dom";
import authService from "@/api/service/authService";
import { useAuthStore } from "@/stores";
import type { Admin } from "@/types";
import { isSuperAdmin } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";

const Account: React.FC = () => {
  const navigate = useNavigate();
  const user = useAuthStore((s) => s.user);
  const setUser = useAuthStore((s) => s.setUser);
  const setLogout = useAuthStore((s) => s.setLogout);

  const load = useCallback(async () => {
    const res = await authService.profile();
    if (res?.code === 200 && res.data) {
      setUser(res.data);
    }
  }, [setUser]);

  useEffect(() => {
    void load();
  }, [load]);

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
    grants: [],
    createTime: "",
    lastLoginTime: null,
  };

  return (
    <div>
      <div className="page-head">
        <h2>个人中心</h2>
      </div>
      <Card title="账号信息" className="account-card">
        <Descriptions column={1} size="small">
          <Descriptions.Item label="登录名">
            <span className="mono">{shown.userName || "-"}</span>
          </Descriptions.Item>
          <Descriptions.Item label="角色">
            {isSuperAdmin(shown) ? <Tag color="gold">超级管理员</Tag> : <Tag>普通用户</Tag>}
          </Descriptions.Item>
          <Descriptions.Item label="创建时间">
            {shown.createTime ? formatTime(shown.createTime) : "—"}
          </Descriptions.Item>
          <Descriptions.Item label="上次登录">
            {shown.lastLoginTime ? formatTime(shown.lastLoginTime) : "—"}
          </Descriptions.Item>
        </Descriptions>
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
