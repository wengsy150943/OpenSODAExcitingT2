package service

import (
	"encoding/json"
	"errors"
	"exciting-opendigger/utils"
	"gorm.io/gorm"
	"io/ioutil"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type RepoInfo struct {
	RepoName    string
	RepoUrl     string
	Month       string
	Dates       []string
	Data        map[string](map[string]interface{})
	SpecialData utils.SpecialDataStructure
}

func parseRepoMonth(key string) (time.Time, bool) {
	month, err := time.Parse("2006-01", key)
	return month, err == nil && month.Year() > 0
}

func sortedMonths(keys []string) []string {
	months := make([]string, 0, len(keys))
	for _, key := range keys {
		if _, ok := parseRepoMonth(key); ok {
			months = append(months, key)
		}
	}
	sort.Strings(months)
	return months
}

// utils.Parse 按 avg 的月份读取整组数据，不能对缺失的分位数或 levels 做类型断言。
func completeStats(data map[string]interface{}, month string) bool {
	for _, field := range Special_Value {
		series, _ := data[field].(map[string]interface{})
		if field == "levels" {
			levels, ok := series[month].([]interface{})
			if !ok {
				return false
			}
			for _, value := range levels {
				if _, ok := value.(float64); !ok {
					return false
				}
			}
		} else if _, ok := series[month].(float64); !ok {
			return false
		}
	}
	return true
}

// 网络响应和旧缓存都从指标数据重建月份，不沿用缓存中可能含年度、季度的 Dates。
func monthlyRepoInfo(name, url, metric string, raw map[string]interface{}) RepoInfo {
	series := raw
	if Special_Metric[metric] {
		series, _ = raw["avg"].(map[string]interface{})
	}
	keys := make([]string, 0, len(series))
	for key := range series {
		keys = append(keys, key)
	}
	values := make(map[string]interface{})
	info := RepoInfo{
		RepoName: name,
		RepoUrl:  url,
		Dates:    sortedMonths(keys),
		Data:     map[string]map[string]interface{}{metric: values},
	}
	if len(info.Dates) == 0 {
		return info
	}

	toParse := values
	if Special_Metric[metric] {
		toParse = make(map[string]interface{})
		for _, field := range Special_Value {
			src, _ := raw[field].(map[string]interface{})
			dst := make(map[string]interface{})
			for _, month := range info.Dates {
				if value, ok := src[month]; ok {
					dst[month] = value
				}
			}
			values[field] = dst
			toParse[field] = dst
		}
		// Data 保留已有的月值，只为完整的月份生成绘图用的统计数据。
		avg := make(map[string]interface{})
		for _, month := range info.Dates {
			if completeStats(values, month) {
				avg[month] = series[month]
			}
		}
		toParse["avg"] = avg
	} else {
		for _, month := range info.Dates {
			values[month] = raw[month]
		}
	}
	if parse, ok := utils.Parse[metric]; ok {
		info.SpecialData = parse(toParse, info.SpecialData)
	}
	return info
}

func GetUrlContent(url string, repo string, metric string) RepoInfo {
	repoName := repo
	response, err := http.Get(url)
	if err != nil {
		panic(err)
	}
	defer response.Body.Close()

	// 解析数据
	println(response.Header)

	body, _ := ioutil.ReadAll(response.Body)
	repoURL := "https://github.com/" + repo

	var temp map[string]interface{}
	err = json.Unmarshal([]byte(body), &temp)
	//有些metric会因为没有数据而不返回json
	if err != nil {
		println("xml error page!")
		retr := RepoInfo{
			RepoName: repoName,
			RepoUrl:  repoURL,
			Month:    "",
			Data:     nil,
			Dates:    nil,
			SpecialData: utils.SpecialDataStructure{
				ActiveDatesAndTimes:             nil,
				NewContributorsDetail:           nil,
				BusFactorDetail:                 nil,
				ActivityDetails:                 nil,
				IssueResponseTime:               nil,
				IssueResolutionDuration:         nil,
				ChangeRequestResponseTime:       nil,
				ChangeRequestResolutionDuration: nil,
				ChangeRequestAge:                nil,
				IssueAge:                        nil,
			},
		}
		return retr
	}
	return monthlyRepoInfo(repo, repoURL, strings.ToLower(metric), temp)
}

// 只隔离 SQLite 读写，命中、刷新和插入共用同一套指标查询逻辑。
type repoMetricCache struct {
	read   func(*utils.CachedRepoInfo, string, string) error
	insert func(string, string, string, string, []string, map[string]map[string]interface{}) error
	update func(string, string, utils.Datestype, utils.Datatype) error
}

func sqliteRepoCache() repoMetricCache {
	if !utils.TableExist("cached_repo_infos") {
		utils.CreateTable(utils.CachedRepoInfo{})
	}
	return repoMetricCache{
		read:   utils.ReadQuerySingleMetric,
		insert: utils.InsertSingleQuery,
		update: utils.UpdateSingleRow,
	}
}

func GetRepoInfoOfMetric(repo, metric string) RepoInfo {
	return sqliteRepoCache().query(repo, metric)
}

func (cache repoMetricCache) query(repo, metric string) RepoInfo {
	// SQLite 查询使用小写键，缓存内容、请求路径和写回也必须使用同一个键。
	metric = strings.ToLower(metric)
	url := "https://oss.x-lab.info/open_digger/github/" + repo + "/" + metric + ".json"
	cachedrepoinfo := utils.CachedRepoInfo{}
	name := repo[strings.LastIndexByte(repo, '/')+1:]
	//先去缓存中查询该repo的信息是否被缓存
	err := cache.read(&cachedrepoinfo, repo, metric)
	//若缓存在sqlite中，则将缓存的值返回
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		//判断缓存是否最新
		//将缓存的修改时间与当前时间做对比,
		currentTime := time.Now()
		updateTime := cachedrepoinfo.UpdatedAt
		duration := currentTime.Sub(updateTime)
		//更新时间超过24小时则重新获取并更新缓存
		if duration > 24*time.Hour {
			temp := GetUrlContent(url, repo, metric)
			err := cache.update(repo, metric, temp.Dates, temp.Data)
			if err != nil {
				panic("update" + repo + " " + metric + " faild")
			}
			temp.RepoName = name
			return temp
		}
		return monthlyRepoInfo(name, cachedrepoinfo.Repourl, metric, cachedrepoinfo.Data[metric])
	}

	ret := GetUrlContent(url, repo, metric)
	ret.RepoName = name
	//查询结果插入缓存
	cache.insert(repo, ret.RepoUrl, metric, "", ret.Dates, ret.Data)

	return ret
}

func GetCertainRepoInfo(repo, metric, month string) RepoInfo {
	return sqliteRepoCache().queryMonth(repo, metric, month)
}

func (cache repoMetricCache) queryMonth(repo, metric, month string) RepoInfo {
	metric = strings.ToLower(metric)
	repoInfo := cache.query(repo, metric)
	repoInfo.Month = month

	// 单月查询不能把已过滤的键或没有数据的月份重新写回结果。
	i := sort.SearchStrings(repoInfo.Dates, month)
	if i == len(repoInfo.Dates) || repoInfo.Dates[i] != month {
		repoInfo.Dates = []string{}
		repoInfo.Data = map[string]map[string]interface{}{metric: {}}
		repoInfo.SpecialData = utils.SpecialDataStructure{}
		return repoInfo
	}

	data := make(map[string](map[string]interface{}))

	// 处理特殊指标
	_, ok := utils.Parse[metric]
	if ok {
		repoInfo.SpecialData.SelectMonth(month)
	}

	// 因为仍然保留一份数据在data里，这部分也要处理，用于show的输出
	if Special_Metric[metric] {
		for k, v := range repoInfo.Data {
			dataMap := make(map[string]interface{})
			for _, val := range Special_Value {
				dataMap[val] = v[val].(map[string]interface{})[month]
			}
			data[k] = map[string]interface{}{month: dataMap}
		}
	} else {
		for k, v := range repoInfo.Data {
			data[k] = map[string]interface{}{month: v[month]}
		}
	}

	repoInfo.Data = data
	repoInfo.Dates = []string{month}

	return repoInfo
}

func GetRepoInfoOfMonth(repo, month string) (repoinfo RepoInfo) {
	MetricPerThread := MetricNum / GoroutinueNum
	var repoinfos [MetricNum]RepoInfo
	var begin, end int
	id := 0
	var wg sync.WaitGroup

	for id < GoroutinueNum {
		wg.Add(1)
		// 划定每个协程处理的范围
		begin = id * MetricPerThread
		if id == GoroutinueNum-1 {
			end = MetricNum
		} else {
			end = (id + 1) * MetricPerThread
		}

		go func(begin int, end int) {
			for i := begin; i < end; i++ {
				repoinfos[i] = GetCertainRepoInfo(repo, Metrics[i], month)
			}
			wg.Done()
		}(begin, end)
		id++
	}
	wg.Wait()

	dateMap := map[string]bool{}
	repoinfo.RepoName = repo
	repoinfo.RepoUrl = repoinfos[0].RepoUrl
	repoinfo.Month = month
	repoinfo.Data = make(map[string](map[string]interface{}))

	for i := 0; i < MetricNum; i++ {
		for _, date := range repoinfos[i].Dates {
			dateMap[date] = true
		}
		repoinfo.Data[Metrics[i]] = repoinfos[i].Data[Metrics[i]]
		repoinfo.SpecialData.MergeSpecialData(repoinfos[i].SpecialData)
	}
	//TODO 修改dates，将dates存储为各个metric的dates的并集
	dates := make([]string, len(dateMap))
	cnt := 0
	for k, _ := range dateMap {
		dates[cnt] = k
		cnt++
	}

	sort.Slice(dates, func(i, j int) bool { return dates[i] < dates[j] })
	repoinfo.Dates = dates
	return repoinfo
}

func GetAllRepoInfo(repo string) (repoinfo RepoInfo) {
	MetricPerThread := MetricNum / GoroutinueNum
	var repoinfos [MetricNum]RepoInfo
	var begin, end int
	id := 0
	var wg sync.WaitGroup

	for id < GoroutinueNum {
		wg.Add(1)
		// 划定每个协程处理的范围
		begin = id * MetricPerThread
		if id == GoroutinueNum-1 {
			end = MetricNum
		} else {
			end = (id + 1) * MetricPerThread
		}

		go func(begin int, end int) {
			for i := begin; i < end; i++ {
				repoinfos[i] = GetRepoInfoOfMetric(repo, Metrics[i])
			}
			wg.Done()
		}(begin, end)
		id++
	}
	wg.Wait()

	dateMap := map[string]bool{}
	repoinfo.RepoName = repo
	repoinfo.RepoUrl = repoinfos[0].RepoUrl
	repoinfo.Data = make(map[string](map[string]interface{}))

	for i := 0; i < MetricNum; i++ {
		for _, date := range repoinfos[i].Dates {
			dateMap[date] = true
		}
		repoinfo.Data[Metrics[i]] = repoinfos[i].Data[Metrics[i]]
		repoinfo.SpecialData.MergeSpecialData(repoinfos[i].SpecialData)
	}

	dates := make([]string, len(dateMap))
	cnt := 0
	for k, _ := range dateMap {
		dates[cnt] = k
		cnt++
	}

	sort.Slice(dates, func(i, j int) bool { return dates[i] < dates[j] })
	repoinfo.Dates = dates
	return repoinfo
}
