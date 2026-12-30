package service

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"exciting-opendigger/utils"
	"gorm.io/gorm"
)

type monthlyTransport struct {
	url, body string
}

func (m monthlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.String() != m.url {
		return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(m.body))}, nil
}

func monthlyResponse(t *testing.T, metric, body string) RepoInfo {
	t.Helper()
	url := "https://example.invalid/org/repo/" + metric + ".json"
	old := http.DefaultTransport
	http.DefaultTransport = monthlyTransport{url, body}
	t.Cleanup(func() { http.DefaultTransport = old })
	return GetUrlContent(url, "org/repo", metric)
}

// 将意外的越界或类型断言 panic 记为该子用例失败，不中断其他回归用例。
func failOnMonthlyPanic(t *testing.T) {
	if err := recover(); err != nil {
		t.Fatalf("unexpected panic: %v", err)
	}
}

func TestRepoInfoMonthlyKeys(t *testing.T) {
	t.Run("activity", func(t *testing.T) {
		info := monthlyResponse(t, "activity", `{
			"2023-11":11.5, "2023":50, "2023Q1":9, "2023-02":0, "2023-01":1,
			"2023-00":2, "2023-13":3, "2023-1":4, "2023-01-raw":5, "":6,
			"异常":7, "20ab-01":8, "2023/01":10, "0000-01":12, "2023-12 ":13
		}`)
		want := map[string]interface{}{"2023-01": 1.0, "2023-02": 0.0, "2023-11": 11.5}
		if !reflect.DeepEqual(info.Dates, []string{"2023-01", "2023-02", "2023-11"}) {
			t.Errorf("Dates = %q", info.Dates)
		}
		if !reflect.DeepEqual(info.Data["activity"], want) {
			t.Errorf("activity = %v, want %v", info.Data["activity"], want)
		}
	})

	t.Run("quantiles", func(t *testing.T) {
		info := monthlyResponse(t, "issue_response_time", `{
			"2023":5, "2023Q1":1,
			"avg":{"2023":9, "2023-12":2.5, "2023Q1":8},
			"levels":{"2023":[9], "2023-12":[1,2], "2023Q1":[8], "2023-01":[3]},
			"quantile_0":{"2023":9, "2023-12":0, "2023Q1":8},
			"quantile_1":{"2023":9, "2023-12":1, "2023Q1":8},
			"quantile_2":{"2023":9, "2023-12":2, "2023Q1":8},
			"quantile_3":{"2023":9, "2023-12":3, "2023Q1":8},
			"quantile_4":{"2023":9, "2023-12":4, "2023Q1":8}
		}`)
		if !reflect.DeepEqual(info.Dates, []string{"2023-12"}) {
			t.Errorf("Dates = %q", info.Dates)
		}
		want := map[string]interface{}{
			"avg":    map[string]interface{}{"2023-12": 2.5},
			"levels": map[string]interface{}{"2023-12": []interface{}{1.0, 2.0}},
		}
		for i := 0; i < 5; i++ {
			want[fmt.Sprintf("quantile_%d", i)] = map[string]interface{}{"2023-12": float64(i)}
		}
		if !reflect.DeepEqual(info.Data["issue_response_time"], want) {
			t.Errorf("unexpected quantile series: %v", info.Data["issue_response_time"])
		}
		stats := utils.QuantileStats{Avg: 2.5, Levels: []int{1, 2}, Quantile: []float64{0, 1, 2, 3, 4}}
		if !reflect.DeepEqual(info.SpecialData.IssueResponseTime, map[string]utils.QuantileStats{"2023-12": stats}) {
			t.Errorf("typed series = %v", info.SpecialData.IssueResponseTime)
		}
	})

	t.Run("no months", func(t *testing.T) {
		info := monthlyResponse(t, "stars", `{"2023":4,"2023Q1":1}`)
		if len(info.Dates) != 0 || len(info.Data["stars"]) != 0 {
			t.Errorf("expected no monthly data, got %q %v", info.Dates, info.Data)
		}
	})

	t.Run("missing avg", func(t *testing.T) {
		defer failOnMonthlyPanic(t)
		info := monthlyResponse(t, "issue_age", `{"levels":{"2023-01":[1]}}`)
		if len(info.Dates) != 0 || len(info.Data["issue_age"]) != 0 || len(info.SpecialData.IssueAge) != 0 {
			t.Errorf("expected no months without avg, got %q %v", info.Dates, info.Data)
		}
	})

	t.Run("partial quantiles", func(t *testing.T) {
		defer failOnMonthlyPanic(t)
		info := monthlyResponse(t, "issue_age", `{"avg":{"2023-01":5,"2023":7}}`)
		avg := info.Data["issue_age"]["avg"]
		if !reflect.DeepEqual(info.Dates, []string{"2023-01"}) || !reflect.DeepEqual(avg, map[string]interface{}{"2023-01": 5.0}) || len(info.SpecialData.IssueAge) != 0 {
			t.Errorf("partial response lost avg or invented stats: %+v", info)
		}
	})

	t.Run("monthly detail arrays", func(t *testing.T) {
		info := monthlyResponse(t, "activity_details", `{"2023":[["annual",12]],"2023-02":[["user",1.5]]}`)
		want := map[string][][]string{"2023-02": {{"user", "1.5"}}}
		if !reflect.DeepEqual(info.Dates, []string{"2023-02"}) || len(info.Data["activity_details"]) != 1 || !reflect.DeepEqual(info.SpecialData.ActivityDetails, want) {
			t.Errorf("activity details = %+v", info)
		}
	})

	t.Run("word cloud", func(t *testing.T) {
		defer failOnMonthlyPanic(t)
		cloud := getWordCloudData(map[string][][]string{
			"2022":    {{"annual", "12"}},
			"2023-02": {{"user", "1.5"}},
		})
		if !reflect.DeepEqual(cloud.Years, []int{2023}) || len(cloud.YearData) != 1 || cloud.YearData[0].Month != 2 {
			t.Errorf("word cloud = %+v", cloud)
		}
		if empty := getWordCloudData(nil); len(empty.Years) != 0 || len(empty.YearData) != 0 {
			t.Errorf("unexpected empty word cloud: %+v", empty)
		}
	})

	t.Run("valid boundaries", func(t *testing.T) {
		info := monthlyResponse(t, "activity", `{"9999-12":12,"0001-01":1}`)
		if !reflect.DeepEqual(info.Dates, []string{"0001-01", "9999-12"}) {
			t.Errorf("Dates = %q", info.Dates)
		}
	})
}

func TestMonthlyCacheAndDownload(t *testing.T) {
	defer failOnMonthlyPanic(t)
	var cached utils.CachedRepoInfo
	if err := cached.Dates.Scan("2023,2023-11,2023Q1,2023-01"); err != nil {
		t.Fatal(err)
	}
	if err := cached.Data.Scan([]byte(`{"activity":{"2023":99,"2023Q1":4,"2023-11":11,"2023-01":1}}`)); err != nil {
		t.Fatal(err)
	}
	info := RepoInfo{Dates: cached.Dates, Data: cached.Data}
	var d SingleDownloadService
	if err := d.SetDataOneMetric(info, "report", "activity"); err != nil {
		t.Fatal(err)
	}
	if d.InitYear != 2023 || d.InitMonth != 1 || !reflect.DeepEqual(d.Dates, []string{"2023-01", "2023-11"}) || !reflect.DeepEqual(d.Data["activity"], []float32{1, 11}) {
		t.Errorf("cached report = %+v", d)
	}
}

func TestMonthlyDownloadEmpty(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dates []string
	}{
		{"empty", []string{}},
		{"nil", nil},
		{"cached blank", []string{""}},
		{"only aggregates", []string{"2023", "2023Q1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer failOnMonthlyPanic(t)
			info := RepoInfo{Dates: tc.dates, Data: map[string]map[string]interface{}{"activity": {}}}
			var d SingleDownloadService
			if err := d.SetData(info, "all"); err != nil {
				t.Fatal(err)
			}
			if err := d.SetDataOneMetric(info, "metric", "activity"); err != nil {
				t.Fatal(err)
			}
			if err := d.SetDataOneMonth(info, "month", 2023, 1, "activity"); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(d, SingleDownloadService{}) {
				t.Errorf("unexpected download for empty input: %+v", d)
			}
		})
	}
}

func TestBatchDownloadMonthlyReuse(t *testing.T) {
	var d BatchDownloadService
	setMetric := func(metric, body string) {
		t.Helper()
		info := monthlyResponse(t, metric, body)
		if err := d.SetData([]RepoInfo{info}, metric); err != nil {
			t.Fatal(err)
		}
	}

	setMetric("openrank", `{"2023-01":4.5}`)
	if d.Cols != 1 || !reflect.DeepEqual(d.Dates, []string{"2023-01"}) || !reflect.DeepEqual(d.Data["org/repo"], []interface{}{4.5}) {
		t.Fatalf("unexpected openrank data: %+v", d)
	}

	setMetric("activity", `{"2023":99,"2023Q1":4}`)
	row, ok := d.Data["org/repo"]
	if len(d.Dates) != 0 || d.Cols != 0 || d.Rows != 1 || !ok || len(row) != 0 {
		t.Errorf("expected a repository row without month columns: %+v", d)
	}
	dir := t.TempDir()
	if err := d.Download(dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "activity.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "RepoName\norg/repo\n" {
		t.Errorf("unexpected activity CSV: %q", data)
	}

	setMetric("stars", `{"2023-02":0}`)
	if d.Cols != 1 || !reflect.DeepEqual(d.Dates, []string{"2023-02"}) || !reflect.DeepEqual(d.Data["org/repo"], []interface{}{0.0}) {
		t.Errorf("unexpected stars data after empty metric: %+v", d)
	}
}

func TestRepoMetricCacheKeys(t *testing.T) {
	const repo = "Org/Repo"
	const repoURL = "https://github.com/Org/Repo"
	const baseURL = "https://oss.x-lab.info/open_digger/github/Org/Repo/"

	cached := func(t *testing.T, raw string) utils.CachedRepoInfo {
		t.Helper()
		row := utils.CachedRepoInfo{Reponame: repo, Repourl: repoURL}
		row.UpdatedAt = time.Now()
		if err := row.Dates.Scan("2023,2023Q1,2023-02,2023-01"); err != nil {
			t.Fatal(err)
		}
		if err := row.Data.Scan([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		return row
	}

	// 存储桩按传入的键精确读写，不替生产代码规范化指标或筛选月份。
	store := func(t *testing.T, rows map[string]utils.CachedRepoInfo) repoMetricCache {
		old := http.DefaultTransport
		http.DefaultTransport = monthlyTransport{} // 默认拒绝任何 HTTP 请求
		t.Cleanup(func() { http.DefaultTransport = old })
		return repoMetricCache{
			read: func(dst *utils.CachedRepoInfo, name, key string) error {
				if name != repo {
					t.Fatalf("unexpected repository: %q", name)
				}
				row, ok := rows[key]
				if !ok {
					return gorm.ErrRecordNotFound
				}
				*dst = row
				return nil
			},
			insert: func(name, url, key, month string, dates []string, data map[string]map[string]interface{}) error {
				if _, exists := rows[key]; exists || name != repo || url != repoURL || month != "" {
					t.Fatalf("unexpected insert: %q %q %q %q", name, url, key, month)
				}
				row := utils.CachedRepoInfo{Reponame: name, Repourl: url, Metric: key, Dates: dates, Data: data}
				row.UpdatedAt = time.Now()
				rows[key] = row
				return nil
			},
			update: func(name, key string, dates utils.Datestype, data utils.Datatype) error {
				row, ok := rows[key]
				if !ok || name != repo {
					t.Fatalf("unexpected update: %q %q", name, key)
				}
				row.Dates, row.Data, row.UpdatedAt = dates, data, time.Now()
				rows[key] = row
				return nil
			},
		}
	}

	t.Run("lowercase hit and downloads", func(t *testing.T) {
		const raw = `{"openrank":{"2023-02":0,"2023":99,"2023Q1":8,"2023-01":4.5,"2023-01-raw":7}}`
		row := cached(t, raw)
		rows := map[string]utils.CachedRepoInfo{"openrank": row}
		cache := store(t, rows)
		info := cache.query(repo, "OpenRank")
		want := map[string]map[string]interface{}{"openrank": {"2023-01": 4.5, "2023-02": 0.0}}
		if !reflect.DeepEqual(info.Dates, []string{"2023-01", "2023-02"}) || !reflect.DeepEqual(info.Data, want) {
			t.Fatalf("cached openrank = %+v", info)
		}
		var single SingleDownloadService
		if err := single.SetDataOneMetric(info, "report", "OpenRank"); err != nil || !reflect.DeepEqual(single.Data["openrank"], []float32{4.5, 0}) {
			t.Errorf("single download: %v, %v", single.Data, err)
		}
		var batch BatchDownloadService
		if err := batch.SetData([]RepoInfo{info}, "OPENRANK"); err != nil || !reflect.DeepEqual(batch.Data["Repo"], []interface{}{4.5, 0.0}) {
			t.Errorf("batch download: %v, %v", batch.Data, err)
		}
		month := cache.queryMonth(repo, "oPeNrAnK", "2023-01")
		if err := single.SetDataOneMonth(month, "month", 2023, 1, "OpenRank"); err != nil || single.MapDataOne["openrank"] != 4.5 {
			t.Errorf("single month: %v, %v", single.MapDataOne, err)
		}
		stored := rows["openrank"]
		if !stored.UpdatedAt.Equal(row.UpdatedAt) || !reflect.DeepEqual(stored.Data, cached(t, raw).Data) {
			t.Error("fresh cache entry was modified")
		}
	})

	t.Run("miss inserts once and another spelling hits", func(t *testing.T) {
		rows := make(map[string]utils.CachedRepoInfo)
		cache := store(t, rows)
		http.DefaultTransport = monthlyTransport{baseURL + "activity.json", `{"2023":99,"2023Q1":4,"2023-03":2.5}`}
		info := cache.query(repo, "AcTiViTy")
		row, ok := rows["activity"]
		want := map[string]map[string]interface{}{"activity": {"2023-03": 2.5}}
		if !ok || len(rows) != 1 || !reflect.DeepEqual([]string(row.Dates), []string{"2023-03"}) {
			t.Fatalf("inserted rows = %+v", rows)
		}
		if !reflect.DeepEqual(row.Data, utils.Datatype(want)) || !reflect.DeepEqual(info.Data, want) {
			t.Fatalf("inserted data = %v, result = %v", row.Data, info.Data)
		}
		http.DefaultTransport = monthlyTransport{}
		if again := cache.query(repo, "ACTIVITY"); !reflect.DeepEqual(again, info) {
			t.Errorf("cache differs from fresh result: %+v", again)
		}
	})

	t.Run("distinct metrics never share values", func(t *testing.T) {
		cache := store(t, map[string]utils.CachedRepoInfo{
			"stars":    cached(t, `{"stars":{"2023-01":7},"openrank":{"2023-01":99}}`),
			"openrank": cached(t, `{"openrank":{"2023-01":4.5}}`),
		})
		stars := cache.query(repo, "StArS")
		rank := cache.query(repo, "OPENRANK")
		if len(stars.Data) != 1 || stars.Data["stars"]["2023-01"] != 7.0 || len(rank.Data) != 1 || rank.Data["openrank"]["2023-01"] != 4.5 {
			t.Errorf("crossed metrics: %v, %v", stars.Data, rank.Data)
		}
		missing := cache.queryMonth(repo, "Stars", "2023Q1")
		if series, ok := missing.Data["stars"]; !ok || len(series) != 0 || len(missing.Dates) != 0 {
			t.Errorf("unexpected non-month result: %+v", missing)
		}
	})

	t.Run("expired entry updates the same key", func(t *testing.T) {
		stale := cached(t, `{"stars":{"2023-01":1}}`)
		stale.UpdatedAt = time.Now().Add(-25 * time.Hour)
		rows := map[string]utils.CachedRepoInfo{"stars": stale}
		cache := store(t, rows)
		http.DefaultTransport = monthlyTransport{baseURL + "stars.json", `{"2023Q1":9,"2023-02":8}`}
		info := cache.query(repo, "Stars")
		row := rows["stars"]
		want := map[string]map[string]interface{}{"stars": {"2023-02": 8.0}}
		if len(rows) != 1 || !reflect.DeepEqual([]string(row.Dates), []string{"2023-02"}) {
			t.Errorf("updated rows = %+v", rows)
		}
		if !reflect.DeepEqual(row.Data, utils.Datatype(want)) || !reflect.DeepEqual(info.Data, want) {
			t.Errorf("updated data = %v, result = %v", row.Data, info.Data)
		}
	})

	t.Run("special metric uses lowercase parser and month key", func(t *testing.T) {
		row := cached(t, `{"issue_response_time":{
			"avg":{"2023":8,"2023-01":2.5},"levels":{"2023-01":[1,2]},
			"quantile_0":{"2023-01":0},"quantile_1":{"2023-01":1},"quantile_2":{"2023-01":2},
			"quantile_3":{"2023-01":3},"quantile_4":{"2023-01":4}}}`)
		cache := store(t, map[string]utils.CachedRepoInfo{"issue_response_time": row})
		month := cache.queryMonth(repo, "Issue_Response_Time", "2023-01")
		values, ok := month.Data["issue_response_time"]["2023-01"].(map[string]interface{})
		stats := month.SpecialData.IssueResponseTime["2023-01"]
		if !ok || values["avg"] != 2.5 || stats.Avg != 2.5 || !reflect.DeepEqual(stats.Quantile, []float64{0, 1, 2, 3, 4}) {
			t.Errorf("mixed-case special metric = %+v", month)
		}
	})
}
