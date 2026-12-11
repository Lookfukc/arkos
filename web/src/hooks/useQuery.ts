import { useMemo } from "react";
import { useLocation } from "react-router-dom";

/**
 * 获取地址栏 query 参数的 Hook
 * 用法：
 * const query = useQuery();
 * const meetingId = query.get("meetingId");
 */
export function useQuery() {
  const { search } = useLocation();
  return useMemo(() => new URLSearchParams(search), [search]);
}
