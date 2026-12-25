import React, { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Button,
  Card,
  Col,
  Modal,
  Popconfirm,
  Row,
  Select,
  Space,
  Statistic,
  Switch,
  Table,
  Tabs,
  Tag,
  Typography,
  message,
} from "antd";
import type { ColumnsType } from "antd/es/table";
import { DeleteOutlined, ReloadOutlined } from "@ant-design/icons";
import clusterService, {
  type ClusterInfo,
  type ClusterNode,
  type ClusterShard,
  type ClusterVolume,
} from "@/api/service/clusterService";
import { useI18n } from "@/contexts/I18nContext";
import { formatSize } from "@/utils/formatSize";
import { formatTime } from "@/utils/time";

// 一张表没取到（比如服务端比控制台旧、没有这个接口）不影响别的表：失败的那张就当是空的。
const soft = <T,>(p: Promise<T>) => p.then(
  (v) => v,
  () => undefined,
);

const Nodes: React.FC = () => {
  const { t } = useI18n();
  const [info, setInfo] = useState<ClusterInfo | null>(null);
  const [shards, setShards] = useState<ClusterShard[]>([]);
  const [volumes, setVolumes] = useState<ClusterVolume[]>([]);
  const [loading, setLoading] = useState(false);
  const [savingReplicas, setSavingReplicas] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [infoRes, shardRes, volumeRes] = await Promise.all([
        soft(clusterService.get()),
        soft(clusterService.shards()),
        soft(clusterService.volumes()),
      ]);
      if (infoRes?.data) setInfo(infoRes.data);
      setShards(shardRes?.data?.shards ?? []);
      setVolumes(volumeRes?.data?.volumes ?? []);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  // 取消投票权、移出节点，之后只剩两台有投票权的节点时服务端回 409，先不给做。
  // 这里把后果给操作的人看；对方确认了才回 true，调用方带着确认再发一次。别的错误照常提示。
  const confirmTwoVoters = (err: unknown): Promise<boolean> =>
    new Promise((resolve) => {
      const e = err as { response?: { status?: number; data?: { msg?: string } } };
      const msg = e?.response?.data?.msg;
      if (e?.response?.status !== 409) {
        message.error(msg ?? t("操作失败，请稍后重试"));
        resolve(false);
        return;
      }
      Modal.confirm({
        title: t("有投票权的节点只剩两台"),
        content: msg ?? t("再停任何一台，整个集群都读写不了，直到它回来"),
        okText: t("仍然这样做"),
        cancelText: t("common.cancel"),
        okButtonProps: { danger: true },
        onOk: () => resolve(true),
        onCancel: () => resolve(false),
      });
    });

  const handleReplicasChange = async (value: number) => {
    setSavingReplicas(true);
    try {
      await clusterService.setReplicas(value);
      message.success(t("副本数已更新，后台将逐步补齐或清理副本"));
      await load();
    } finally {
      setSavingReplicas(false);
    }
  };

  const handleToggleVoter = async (node: ClusterNode, checked: boolean) => {
    setBusyId(node.id);
    try {
      try {
        await clusterService.setVoter(node.id, checked);
      } catch (err) {
        if (!(await confirmTwoVoters(err))) return;
        await clusterService.setVoter(node.id, checked, true);
      }
      message.success(checked ? t("已授予投票权") : t("已取消投票权"));
      await load();
    } finally {
      setBusyId(null);
    }
  };

  const handleRemove = async (node: ClusterNode) => {
    setBusyId(node.id);
    try {
      try {
        await clusterService.removeNode(node.id);
      } catch (err) {
        if (!(await confirmTwoVoters(err))) return;
        await clusterService.removeNode(node.id, true);
      }
      message.success(t("节点已移除"));
      await load();
    } finally {
      setBusyId(null);
    }
  };

  const nodes = info?.nodes ?? [];
  const onlineCount = nodes.filter((n) => n.status === "online").length;
  const health = info?.health ?? {
    shards: 0, volumes: 0, underReplicated: 0, unavailable: 0,
    volumesUnderReplicated: 0, volumesUnavailable: 0, volumesBehind: 0,
  };
  const warn = (n: number) => (n > 0 ? { color: "#d48806" } : undefined);
  const danger = (n: number) => (n > 0 ? { color: "#cf1322" } : undefined);
  // 正在移出的节点马上就不算了。
  const members = nodes.filter((n) => n.status !== "removing");
  const voters = members.filter((n) => n.voter).length;

  const statusTag = (status: string) => {
    if (status === "online") return <Tag color="success">{t("在线")}</Tag>;
    if (status === "removing") return <Tag color="warning">{t("移除中")}</Tag>;
    return <Tag color="error">{t("离线")}</Tag>;
  };

  const shardStateTag = (state: string) => {
    if (state === "ready") return <Tag color="success">{t("就绪")}</Tag>;
    if (state === "splitting") return <Tag color="warning">{t("切分中")}</Tag>;
    return <Tag color="processing">{t("建立中")}</Tag>;
  };

  const volumeStateTag = (state: string) => {
    if (state === "open") return <Tag color="processing">{t("在写")}</Tag>;
    if (state === "sealed") return <Tag>{t("已封口")}</Tag>;
    if (state === "compacting") return <Tag color="warning">{t("压实中")}</Tag>;
    if (state === "retiring") return <Tag color="error">{t("待删除")}</Tag>;
    return <Tag>{state}</Tag>;
  };

  const columns: ColumnsType<ClusterNode> = [
    {
      title: t("节点名"),
      dataIndex: "id",
      key: "id",
      render: (id: string, record) => (
        <Space size={6} wrap>
          <Typography.Text strong>{id}</Typography.Text>
          {record.isLeader && <Tag color="blue">{t("主节点")}</Tag>}
          {record.isSelf && <Tag>{t("当前节点")}</Tag>}
        </Space>
      ),
    },
    {
      title: t("内部地址"),
      dataIndex: "addr",
      key: "addr",
      render: (addr: string) => <Typography.Text code>{addr || "-"}</Typography.Text>,
    },
    {
      title: t("状态"),
      dataIndex: "status",
      key: "status",
      width: 100,
      render: (status: string) => statusTag(status),
    },
    {
      title: t("投票权"),
      dataIndex: "voter",
      key: "voter",
      width: 110,
      render: (voter: boolean, record) => (
        <Switch
          size="small"
          checked={voter}
          loading={busyId === record.id}
          disabled={nodes.length <= 1 || record.status !== "online"}
          onChange={(checked) => handleToggleVoter(record, checked)}
        />
      ),
    },
    {
      title: t("卷占用"),
      dataIndex: "volBytes",
      key: "volBytes",
      render: (bytes: number) => formatSize(bytes || 0),
    },
    {
      title: t("落后的卷数"),
      dataIndex: "behind",
      key: "behind",
      render: (n: number) => (n > 0 ? <Tag color="warning">{n}</Tag> : "-"),
    },
    {
      title: t("磁盘剩余 / 总量"),
      key: "disk",
      render: (_, record) =>
        record.diskTotal > 0
          ? `${formatSize(record.diskFree)} / ${formatSize(record.diskTotal)}`
          : "-",
    },
    {
      title: t("版本"),
      dataIndex: "version",
      key: "version",
      render: (v: string) => v || "-",
    },
    {
      title: t("最近心跳"),
      dataIndex: "lastSeen",
      key: "lastSeen",
      render: (v: string) => formatTime(v),
    },
    {
      title: t("common.actions"),
      key: "action",
      width: 100,
      render: (_, record) => (
        <Popconfirm
          title={t("确认移除该离线节点吗")}
          description={t("移除后将摘掉该节点的副本登记，缺失的副本由后台控制器自动补齐")}
          disabled={record.isSelf || record.status === "online"}
          onConfirm={() => handleRemove(record)}
        >
          <Button
            type="link"
            danger
            size="small"
            icon={<DeleteOutlined />}
            loading={busyId === record.id}
            disabled={record.isSelf || record.status === "online"}
          >
            {t("移除")}
          </Button>
        </Popconfirm>
      ),
    },
  ];

  // 主节点、落后多少，都是被问到的这台节点当时看到的，别台看到的可能不一样
  const shardColumns: ColumnsType<ClusterShard> = [
    {
      title: t("编号"),
      dataIndex: "id",
      key: "id",
      render: (id: string) => <Typography.Text strong>{id}</Typography.Text>,
    },
    {
      title: t("种类"),
      dataIndex: "kind",
      key: "kind",
      render: (kind: string) =>
        kind === "root" ? <Tag color="gold">{t("根分区")}</Tag> : <Tag>{t("对象分区")}</Tag>,
    },
    {
      title: t("状态"),
      dataIndex: "state",
      key: "state",
      width: 100,
      render: (state: string) => shardStateTag(state),
    },
    {
      title: t("主节点"),
      dataIndex: "leader",
      key: "leader",
      render: (leader: string) =>
        leader ? (
          <Space size={6} wrap>
            <Typography.Text>{leader}</Typography.Text>
            {leader === info?.nodeId && <Tag>{t("当前节点")}</Tag>}
          </Space>
        ) : (
          <Tag color="warning">{t("选择中")}</Tag>
        ),
    },
    {
      title: t("副本（有投票权的在前）"),
      dataIndex: "replicas",
      key: "replicas",
      render: (list: string[], record) => (
        <Space size={[4, 4]} wrap>
          {list.map((n, i) => (
            <Tag key={n} color={i < record.voters ? "blue" : undefined}>
              {n}
            </Tag>
          ))}
        </Space>
      ),
    },
    {
      title: t("对象数"),
      dataIndex: "objects",
      key: "objects",
      render: (n: number) => (n || 0).toLocaleString(),
    },
    {
      title: t("元数据大小"),
      dataIndex: "bytes",
      key: "bytes",
      render: (n: number) => formatSize(n || 0),
    },
    {
      title: t("本机这份"),
      key: "local",
      render: (_, record) => {
        if (!record.here) return "-";
        const lag = record.last - record.applied;
        return lag > 0 ? t("本机落后 {n} 条", { n: lag }) : t("已追上");
      },
    },
  ];

  // 没封口的卷大小服务端还不知道，这台节点上有这一份就显示这一份的长度
  const volumeColumns: ColumnsType<ClusterVolume> = [
    {
      title: t("编号"),
      dataIndex: "id",
      key: "id",
      render: (id: string) => <Typography.Text style={{ wordBreak: "break-all" }}>{id}</Typography.Text>,
    },
    {
      title: t("状态"),
      dataIndex: "state",
      key: "state",
      width: 100,
      render: (state: string) => volumeStateTag(state),
    },
    {
      title: t("主副本"),
      dataIndex: "primary",
      key: "primary",
      render: (v: string) => v || "-",
    },
    {
      title: t("副本"),
      dataIndex: "replicas",
      key: "replicas",
      render: (list: string[]) => list.join(", "),
    },
    {
      title: t("大小"),
      key: "size",
      render: (_, record) =>
        record.size > 0 ? formatSize(record.size) : record.here ? formatSize(record.length) : "-",
    },
    {
      title: t("活数据"),
      dataIndex: "live",
      key: "live",
      // 活数据是封口时统计的，在写的卷还没有这个数
      render: (n: number, record) => (record.state === "open" ? "-" : formatSize(n || 0)),
    },
    {
      title: t("本机这份"),
      key: "local",
      render: (_, record) => (record.here ? formatSize(record.length) : t("没有")),
    },
    {
      title: t("创建时间"),
      dataIndex: "createTime",
      key: "createTime",
      render: (v: string) => formatTime(v),
    },
    {
      title: t("封口时间"),
      dataIndex: "sealedAt",
      key: "sealedAt",
      // 没封口的卷，这个字段是零值时间（0001 年）
      render: (v?: string) => (v && !v.startsWith("0001-") ? formatTime(v) : "-"),
    },
  ];

  return (
    <Space direction="vertical" size={16} style={{ width: "100%" }}>
      {health.unavailable > 0 && (
        <Alert
          type="error"
          showIcon
          message={t("当前有 {n} 个分区没有任何在线副本，这些分区里的对象暂时读写不了", {
            n: health.unavailable,
          })}
        />
      )}
      {health.volumesUnavailable > 0 && (
        <Alert
          type="error"
          showIcon
          message={t("当前有 {n} 个卷没有任何在线副本，卷里的数据暂时读不了", {
            n: health.volumesUnavailable,
          })}
        />
      )}
      {voters === 2 && (
        <Alert
          type="warning"
          showIcon
          message={t(
            "集群里现在有两台有投票权的节点：任何一台停了，整个集群读写都不可用，直到它回来。再加一台，就能坏一台照常读写",
          )}
        />
      )}

      <Row gutter={[16, 16]}>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("在线节点")}
              value={onlineCount}
              suffix={`/ ${nodes.length}`}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic title={t("元数据分区数")} value={health.shards} />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("缺副本分区数")}
              value={health.underReplicated}
              valueStyle={warn(health.underReplicated)}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("不可用分区数")}
              value={health.unavailable}
              valueStyle={danger(health.unavailable)}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic title={t("卷数")} value={health.volumes} />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("缺副本卷数")}
              value={health.volumesUnderReplicated}
              valueStyle={warn(health.volumesUnderReplicated)}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("落后的卷数")}
              value={health.volumesBehind}
              valueStyle={warn(health.volumesBehind)}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("不可用卷数")}
              value={health.volumesUnavailable}
              valueStyle={danger(health.volumesUnavailable)}
            />
          </Card>
        </Col>
      </Row>

      <Card
        title={t("集群节点")}
        extra={
          <Space>
            <span>{t("目标副本数")}</span>
            <Select
              size="small"
              style={{ width: 90 }}
              value={info?.replicas ?? 1}
              loading={savingReplicas}
              onChange={handleReplicasChange}
              options={[
                { value: 1, label: t("1 份") },
                { value: 2, label: t("2 份") },
                { value: 3, label: t("3 份") },
              ]}
            />
            <Button icon={<ReloadOutlined />} onClick={load} loading={loading}>
              {t("common.refresh")}
            </Button>
          </Space>
        }
      >
        <Tabs
          defaultActiveKey="nodes"
          items={[
            {
              key: "nodes",
              label: `${t("节点")} (${nodes.length})`,
              children: (
                <Table<ClusterNode>
                  rowKey="id"
                  loading={loading}
                  columns={columns}
                  dataSource={nodes}
                  pagination={false}
                  scroll={{ x: 1100 }}
                />
              ),
            },
            {
              key: "shards",
              label: `${t("分区")} (${shards.length})`,
              children: (
                <Table<ClusterShard>
                  rowKey="id"
                  loading={loading}
                  columns={shardColumns}
                  dataSource={shards}
                  pagination={false}
                  scroll={{ x: 900 }}
                />
              ),
            },
            {
              key: "volumes",
              label: `${t("卷")} (${volumes.length})`,
              children: (
                <Table<ClusterVolume>
                  rowKey="id"
                  loading={loading}
                  columns={volumeColumns}
                  dataSource={volumes}
                  pagination={{ pageSize: 20, hideOnSinglePage: true }}
                  scroll={{ x: 1000 }}
                />
              ),
            },
          ]}
        />
      </Card>
    </Space>
  );
};

export default Nodes;
