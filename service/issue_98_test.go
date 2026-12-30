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

	"exciting-opendigger/utils"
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
