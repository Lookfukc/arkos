import http from "../index";
import type { Overview } from "@/types";

const overviewService = {
  /** 获取系统概览、流量趋势与存储桶分布 */
  get(range: "24h" | "7d" = "24h") {
    return http.get<Overview>("/overview", { range }, { _silent: true });
  },
};

export default overviewService;
