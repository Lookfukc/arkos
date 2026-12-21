package admin

import (
	"errors"

	"github.com/gin-gonic/gin"

	"gitee.com/xie-fanlei/arkos/internal/httpx"
	"gitee.com/xie-fanlei/arkos/internal/store"
)

type clusterNodeView struct {
	store.Node
	IsSelf   bool `json:"isSelf"`
	IsLeader bool `json:"isLeader"`
}

func (s *Server) clusterInfo(c *gin.Context) {
	ctx := c.Request.Context()
	nodes, err := s.e.Meta.ListNodes(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	replicas := s.e.Replicas()
	health, err := s.e.Meta.ClusterHealth(ctx)
	if err != nil {
		s.fail(c, err)
		return
	}
	selfID := s.e.NodeID()
	leaderID := s.e.LeaderID()
	views := make([]clusterNodeView, len(nodes))
	for i, n := range nodes {
		views[i] = clusterNodeView{
			Node:     n,
			IsSelf:   n.ID == selfID,
			IsLeader: n.ID == leaderID,
		}
	}
	httpx.OK(c, gin.H{
		"nodeId":   selfID,
		"leaderId": leaderID,
		"replicas": replicas,
		"health":   health,
		"nodes":    views,
	})
}

// clusterShards 给控制台「分区」页签：分区表，加上这台节点此刻看到的主节点和它自己的进度。
func (s *Server) clusterShards(c *gin.Context) {
	list, err := s.e.Meta.ShardTable(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"shards": list})
}

// clusterVolumes 给控制台「卷」页签：卷表，加上这台节点上每一份的情况。
func (s *Server) clusterVolumes(c *gin.Context) {
	list, err := s.e.Meta.VolumeTable(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"volumes": list})
}

func (s *Server) setClusterReplicas(c *gin.Context) {
	var req struct {
		Replicas int `json:"replicas"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if req.Replicas < 1 || req.Replicas > 3 {
		httpx.Fail(c, httpx.Invalid("副本数必须在 1 到 3 之间"))
		return
	}
	if err := s.e.SetReplicas(c.Request.Context(), req.Replicas); err != nil {
		httpx.Fail(c, httpx.Invalid(err.Error()))
		return
	}
	s.audit(c, "cluster.replicas", "cluster", gin.H{"replicas": req.Replicas})
	httpx.OK(c, gin.H{"replicas": req.Replicas})
}

func (s *Server) setNodeVoter(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Voter bool `json:"voter"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if err := s.e.SetNodeVoter(c.Request.Context(), id, req.Voter); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Fail(c, httpx.NotFound("节点不存在"))
			return
		}
		httpx.Fail(c, httpx.Invalid(err.Error()))
		return
	}
	s.audit(c, "cluster.voter", id, gin.H{"voter": req.Voter})
	httpx.OK(c, gin.H{"id": id, "voter": req.Voter})
}

func (s *Server) removeClusterNode(c *gin.Context) {
	id := c.Param("id")
	if err := s.e.RemoveNode(c.Request.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Fail(c, httpx.NotFound("节点不存在"))
			return
		}
		httpx.Fail(c, httpx.Invalid(err.Error()))
		return
	}
	s.audit(c, "cluster.remove", id, nil)
	httpx.OK(c, gin.H{"removed": id})
}
