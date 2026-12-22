package repository

import (
	"context"
	"fmt"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Wei-Shaw/sub2api/ent/apikey"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *apiKeyRepository) IsFusionKeyID(ctx context.Context, owner, id int64) (bool, error) {
	return r.activeQuery().Where(apikey.IDEQ(id), apikey.UserIDEQ(owner), apikey.KeyHasPrefix(service.FusionKeyPrefix)).Exist(ctx)
}

func (r *apiKeyRepository) FusionKeys(ctx context.Context, owner int64, ids []int64, candidates bool) ([]*service.APIKey, error) {
	q := r.activeQuery().Where(apikey.UserIDEQ(owner), apikey.GroupIDNotNil(), apikey.Not(apikey.KeyHasPrefix(service.FusionKeyPrefix)))
	if ids != nil {
		q.Where(apikey.IDIn(ids...))
	}
	if candidates {
		q.Where(apikey.StatusEQ(service.StatusActive)).Order(apikey.ByID())
		if ids == nil {
			q.Select(apikey.FieldKey)
		}
	}
	rows, err := authKeyQuery(q).All(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]*service.APIKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, apiKeyEntityToService(row))
	}
	return keys, nil
}

func (r *apiKeyRepository) CreateFusion(ctx context.Context, key *service.APIKey, routes []service.FusionRoute) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	writer := &apiKeyRepository{client: tx.Client()}
	if err = writer.Create(ctx, key); err != nil {
		return err
	}
	for len(routes) > 0 {
		batch := routes[:min(len(routes), 200)]
		values := make([]string, len(batch))
		args := make([]any, 0, 4*len(batch))
		for i, v := range batch {
			n := len(args)
			values[i] = fmt.Sprintf("($%d,$%d,$%d,$%d)", n+1, n+2, n+3, n+4)
			args = append(args, key.ID, v.Model, v.SourceID, v.GroupID)
		}
		_, err = tx.Client().ExecContext(ctx, "INSERT INTO api_key_fusion_routes (fusion_key_id,model,source_key_id,group_id) VALUES "+strings.Join(values, ","), args...)
		if err != nil {
			return err
		}
		routes = routes[len(batch):]
	}
	return tx.Commit()
}

// 用联合主键定位来源，同时核对所属用户、原分组和融合 Key 的当前状态。
func (r *apiKeyRepository) FusionKeyForModel(ctx context.Context, key *service.APIKey, model string) (*service.APIKey, error) {
	q := r.activeQuery().Where(apikey.UserIDEQ(key.UserID), apikey.Not(apikey.KeyHasPrefix(service.FusionKeyPrefix)), func(s *entsql.Selector) {
		route := entsql.Table("api_key_fusion_routes")
		parent := entsql.Table(apikey.Table).As("parent_key")
		s.Join(route).On(s.C(apikey.FieldID), route.C("source_key_id"))
		s.Join(parent).On(route.C("fusion_key_id"), parent.C(apikey.FieldID))
		s.Where(entsql.And(
			entsql.EQ(route.C("fusion_key_id"), key.ID),
			entsql.EQ(route.C("model"), model),
			entsql.ColumnsEQ(route.C("group_id"), s.C(apikey.FieldGroupID)),
			entsql.EQ(parent.C(apikey.FieldUserID), key.UserID),
			entsql.EQ(parent.C(apikey.FieldStatus), service.StatusActive),
			entsql.IsNull(parent.C(apikey.FieldDeletedAt)),
		))
	})
	return r.getForAuth(ctx, q)
}

func (r *apiKeyRepository) FusionRoutes(ctx context.Context, key *service.APIKey) ([]service.FusionRoute, error) {
	query := `SELECT r.model,r.source_key_id,r.group_id FROM api_key_fusion_routes r
		JOIN api_keys k ON k.id=r.fusion_key_id
		WHERE k.id=$1 AND k.user_id=$2 AND k.deleted_at IS NULL AND k.status='active'
		ORDER BY r.model`
	rows, err := r.sql.QueryContext(ctx, query, key.ID, key.UserID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var routes []service.FusionRoute
	for rows.Next() {
		var route service.FusionRoute
		if err := rows.Scan(&route.Model, &route.SourceID, &route.GroupID); err != nil {
			return nil, err
		}
		routes = append(routes, route)
	}
	return routes, rows.Err()
}
