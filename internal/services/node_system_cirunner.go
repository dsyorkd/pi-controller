package services

import (
	"context"
	"fmt"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// CIRunnerAgent is what the build runner needs from a node's agent. The node's agent client has it; a stand-in that does
// not is answered as an agent that is too old.
type CIRunnerAgent interface {
	GetCIRunner(ctx context.Context, node *models.Node) (*pb.CIRunnerStatus, error)
	EnableCIRunner(ctx context.Context, node *models.Node, req *pb.EnableCIRunnerRequest) (*pb.CIRunnerStatus, error)
	DisableCIRunner(ctx context.Context, node *models.Node) (*pb.CIRunnerStatus, error)
}

// CIRunnerRequest turns build jobs on. The token is the Git server's registration token. It goes to the node and is
// written nowhere here: not in the database, the record of actions or the log.
type CIRunnerRequest struct {
	GitURL string   `json:"git_url"`
	Token  string   `json:"token"`
	Name   string   `json:"name,omitempty"`
	Labels []string `json:"labels,omitempty"`
}

func (s *NodeSystemService) ciAgent() (CIRunnerAgent, error) {
	a, ok := s.agent.(CIRunnerAgent)
	if !ok {
		return nil, ErrAgentTooOld
	}
	return a, nil
}

// CIRunner reads the state of build jobs on a node. It only reads, so it is not recorded.
func (s *NodeSystemService) CIRunner(ctx context.Context, nodeID uint) (*pb.CIRunnerStatus, error) {
	a, err := s.ciAgent()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := a.GetCIRunner(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// EnableCIRunner turns build jobs on. It is recorded before the node is asked, with the Git server and the runner's
// name but never the token.
func (s *NodeSystemService) EnableCIRunner(ctx context.Context, nodeID uint, req CIRunnerRequest, actor string) (*pb.CIRunnerStatus, error) {
	if len(req.GitURL) > 256 || len(req.Token) > 256 || len(req.Name) > 63 || len(req.Labels) > 8 {
		return nil, fmt.Errorf("%w: something is too long", ErrInvalidInput)
	}
	for _, l := range req.Labels {
		if len(l) > 330 {
			return nil, fmt.Errorf("%w: a label is too long", ErrInvalidInput)
		}
	}
	a, err := s.ciAgent()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	detail := "Git server " + req.GitURL
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "ci", Action: "enable", Target: "build jobs", Detail: detail, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	out, err := a.EnableCIRunner(ctx, node, &pb.EnableCIRunnerRequest{GitUrl: req.GitURL, Token: req.Token, Name: req.Name, Labels: req.Labels})
	return s.finishCIAction(rec, detail, out, err)
}

// DisableCIRunner turns build jobs off.
func (s *NodeSystemService) DisableCIRunner(ctx context.Context, nodeID uint, actor string) (*pb.CIRunnerStatus, error) {
	a, err := s.ciAgent()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "ci", Action: "disable", Target: "build jobs", Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	out, err := a.DisableCIRunner(ctx, node)
	return s.finishCIAction(rec, "", out, err)
}

func (s *NodeSystemService) finishCIAction(rec *models.NodeAction, detail string, out *pb.CIRunnerStatus, err error) (*pb.CIRunnerStatus, error) {
	if err != nil {
		result, d := models.NodeActionFailed, ""
		if timedOut(err) {
			result, d = models.NodeActionUnknown, "no answer in time; read the node again to see what was done"
		}
		err = systemAgentError(err)
		if d == "" {
			d = err.Error()
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": d}).Error
		return nil, err
	}
	_ = s.db.DB().Model(rec).Updates(map[string]any{"result": models.NodeActionOK, "detail": detail}).Error
	return out, nil
}
