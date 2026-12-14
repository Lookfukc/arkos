import http from "@/api";

export interface ClusterNode {
  id: string;
  addr: string;
  hostname: string;
  version: string;
  startedAt: string;
  lastSeen: string;
  status: "online" | "offline" | "removing" | string;
  voter: boolean;
  diskTotal: number;
  diskFree: number;
  chunkBytes: number;
  isSelf: boolean;
  isLeader: boolean;
}

export interface ClusterHealth {
  totalChunks: number;
  underReplicated: number;
  unavailable: number;
}

export interface ClusterInfo {
  nodeId: string;
  leaderId: string;
  replicas: number;
  health: ClusterHealth;
  nodes: ClusterNode[];
}

const clusterService = {
  get: () => http.get<ClusterInfo>("/cluster"),
  setReplicas: (replicas: number) => http.put<{ replicas: number }>("/cluster/replicas", { replicas }),
  setVoter: (id: string, voter: boolean) =>
    http.put<{ id: string; voter: boolean }>(`/cluster/nodes/${encodeURIComponent(id)}/voter`, { voter }),
  removeNode: (id: string) => http.delete<{ removed: string }>(`/cluster/nodes/${encodeURIComponent(id)}`),
};

export default clusterService;
