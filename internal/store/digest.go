package store

import (
	"context"
	"time"
)

// LatestDemoDay 返回当前账号演示站点已写入的最新 GA 自然日。日期不做时区换算。
func (s *Store) LatestDemoDay(ctx context.Context) (time.Time, error) {
	var day *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT max(d.date) FROM ga_daily d
		JOIN sites s ON s.id=d.site_id WHERE s.user_id=$1 AND s.demo`, UserID(ctx)).Scan(&day)
	if err != nil || day == nil {
		return time.Time{}, err
	}
	return *day, nil
}

// DigestStats 的两个来源分别与各自统计日的七天前比较。nil 表示没有日记录，0 表示已记录为零。
type DigestStats struct {
	Visitors, PreviousVisitors, Views, PreviousViews         *int
	SearchDay                                                *time.Time
	Clicks, PreviousClicks, Impressions, PreviousImpressions *int
}

func (s *Store) DigestStats(ctx context.Context, siteID int64, day time.Time) (DigestStats, error) {
	var v DigestStats
	err := s.Pool.QueryRow(ctx, `SELECT ga.active_users, prev.active_users, ga.page_views, prev.page_views,
		gsc.date, gsc.clicks, old.clicks, gsc.impressions, old.impressions
		FROM sites s
		LEFT JOIN ga_daily ga ON ga.site_id=s.id AND ga.date=$2::date
		LEFT JOIN ga_daily prev ON prev.site_id=s.id AND prev.date=$2::date-7
		LEFT JOIN LATERAL (SELECT date, clicks, impressions FROM gsc_daily
			WHERE site_id=s.id AND date BETWEEN $2::date-4 AND $2::date ORDER BY date DESC LIMIT 1) gsc ON true
		LEFT JOIN gsc_daily old ON old.site_id=s.id AND old.date=gsc.date-7
		WHERE s.id=$1 AND s.user_id=$3`, siteID, day.Format(time.DateOnly), UserID(ctx)).
		Scan(&v.Visitors, &v.PreviousVisitors, &v.Views, &v.PreviousViews, &v.SearchDay,
			&v.Clicks, &v.PreviousClicks, &v.Impressions, &v.PreviousImpressions)
	return v, err
}

type DigestPage struct {
	Path            string
	Views, Previous int
}

// DigestPages 只比较两天都有记录的页面。同步时可能裁掉长尾页面，缺一行不能当作零浏览。
func (s *Store) DigestPages(ctx context.Context, site Site, day time.Time, rising bool) ([]DigestPage, error) {
	rows, err := s.Pool.Query(ctx, `SELECT p.path,p.page_views,old.page_views
		FROM ga_daily_pages p JOIN ga_daily_pages old
			ON old.site_id=p.site_id AND old.path=p.path AND old.date=p.date-7
		JOIN sites s ON s.id=p.site_id AND s.user_id=$3
		WHERE p.site_id=$1 AND p.date=$2::date AND NOT (p.path LIKE ANY($4::text[]))
			AND CASE WHEN $5 THEN p.page_views>old.page_views ELSE p.page_views<old.page_views END
		ORDER BY abs(p.page_views-old.page_views) DESC,p.path LIMIT 2`,
		site.ID, day.Format(time.DateOnly), UserID(ctx), site.ExcludedPathPatterns(), rising)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pages []DigestPage
	for rows.Next() {
		var p DigestPage
		if err := rows.Scan(&p.Path, &p.Views, &p.Previous); err != nil {
			return nil, err
		}
		pages = append(pages, p)
	}
	return pages, rows.Err()
}
