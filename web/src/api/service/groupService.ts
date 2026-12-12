import http from "../index";
import type { Grant, UserGroup } from "@/types";

const one = (id: number) => `/groups/${id}`;

export interface GroupPayload {
  name: string;
  description: string;
  grants: Grant[];
  memberIds: number[];
}

// 用户组只有超级管理员能管理，普通用户调这些接口会得到 403
const groupService = {
  list() {
    return http.get<UserGroup[]>("/groups");
  },
  create(payload: GroupPayload) {
    return http.post<UserGroup>("/groups", payload);
  },
  update(id: number, payload: GroupPayload) {
    return http.put<UserGroup>(one(id), payload);
  },
  remove(id: number) {
    return http.delete<null>(one(id));
  },
};

export default groupService;
