import http from "@/api";

export interface ClusterNode {
  id: string;
  addr: string;
  hostname: string;
  version: string;
  startTime: string;
  lastSeen: string;
  status: "online" | "offline" | "removing" | string;
  voter: boolean;
  diskTotal: number;
  diskFree: number;
  volBytes: number;
  /** 本机当副本、却比主副本短的卷数 */
  behind: number;
  isSelf: boolean;
  isLeader: boolean;
}

export interface ClusterHealth {
  total: number;
  online: number;
  leader: string;
  replicas: number;
  shards: number;
  underReplicated: number;
  unavailable: number;
  volumes: number;
  volumesUnderReplicated: number;
  volumesUnavailable: number;
  volumesBehind: number;
}

export interface ClusterInfo {
  nodeId: string;
  leaderId: string;
  replicas: number;
  health: ClusterHealth;
  nodes: ClusterNode[];
}

/** 一个元数据分区。leader / applied / last / here 是被问到的那台节点当时看到的情况 */
export interface ClusterShard {
  id: string;
  kind: "root" | "object" | string;
  start: string;
  end: string;
  replicas: string[];
  /** 前几个副本有投票权 */
  voters: number;
  state: "opening" | "ready" | "splitting" | string;
  objects: number;
  bytes: number;
  /** 这台节点认出的主节点；刚换人、还在选的时候是空 */
  leader: string;
  applied: number;
  last: number;
  /** 这台节点存着这个分区 */
  here: boolean;
}

/** 一个数据卷。here / length 是被问到的那台节点上这一份的情况 */
export interface ClusterVolume {
  id: string;
  primary: string;
  replicas: string[];
  size: number;
  live: number;
  state: "open" | "sealed" | "compacting" | "retiring" | string;
  createTime: string;
  sealedAt?: string;
  here: boolean;
  length: number;
}

const clusterService = {
  get: () => http.get<ClusterInfo>("/cluster"),
  shards: () => http.get<{ shards: ClusterShard[] }>("/cluster/shards"),
  volumes: () => http.get<{ volumes: ClusterVolume[] }>("/cluster/volumes"),
  setReplicas: (replicas: number) => http.put<{ replicas: number }>("/cluster/replicas", { replicas }),
  // 取消投票权、移出节点之后如果只剩两台有投票权的节点，服务端回 409，先不给做；
  // 页面把后果给操作的人看，确认了带上 confirmTwoVoters=true 再发一次。错误提示由页面自己弹，所以不走全局的。
  setVoter: (id: string, voter: boolean, confirmTwoVoters = false) =>
    http.put<{ id: string; voter: boolean }>(`/cluster/nodes/${encodeURIComponent(id)}/voter`, { voter }, {
      params: confirmTwoVoters ? { confirmTwoVoters: "true" } : undefined,
      _silent: true,
    }),
  removeNode: (id: string, confirmTwoVoters = false) =>
    http.delete<{ removed: string }>(
      `/cluster/nodes/${encodeURIComponent(id)}`,
      confirmTwoVoters ? { confirmTwoVoters: "true" } : undefined,
      { _silent: true },
    ),
};

export default clusterService;
