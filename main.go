package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/joho/godotenv"
	"github.com/wcharczuk/go-chart/v2"
	"go.massbots.xyz/pkg/monitor"
	tele "gopkg.in/telebot.v3"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const tonTokenId = "ton_EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"
const poolLiquidityMin = 500

type PoolRelationship struct {
	Data struct {
		Id string `json:"id"`
	} `json:"data"`
}

type Pool struct {
	Attributes struct {
		BaseTokenPriceUsd     string `json:"base_token_price_usd"`
		Address               string `json:"address"`
		Name                  string `json:"name"`
		PoolCreatedAt         string `json:"pool_created_at"`
		FdvUsd                string `json:"fdv_usd"`
		PriceChangePercentage struct {
			H24 string `json:"h24"`
		} `json:"price_change_percentage"`
		VolumeUsd struct {
			H24 string `json:"h24"`
		} `json:"volume_usd"`
		ReserveInUsd string `json:"reserve_in_usd"`
	} `json:"attributes"`
	Relationships struct {
		BaseToken  PoolRelationship `json:"base_token"`
		QuoteToken PoolRelationship `json:"quote_token"`
		Dex        PoolRelationship `json:"dex"`
	} `json:"relationships"`
}

type IncludedAttributes struct {
	Address  string `json:"address"`
	Name     string `json:"name"`
	Symbol   string `json:"symbol"`
	ImageUrl string `json:"image_url"`
}

type SearchPoolsResponse struct {
	Data []Pool `json:"data"`
}

func (r SearchPoolsResponse) filtered() (res []Pool) {
	for _, pool := range r.Data {
		poolLiquidity, err := strconv.ParseFloat(pool.Attributes.ReserveInUsd, 64)
		if err != nil {
			log.Println(err)
			continue
		}
		if pool.Relationships.QuoteToken.Data.Id == tonTokenId && poolLiquidity >= poolLiquidityMin {
			res = append(res, pool)
		}
	}

	return
}

type GetPoolResponse struct {
	Data     Pool `json:"data"`
	Included []struct {
		Id         string             `json:"id"`
		Type       string             `json:"type"`
		Attributes IncludedAttributes `json:"attributes"`
	} `json:"included"`
}

func (r GetPoolResponse) mappedIncAttr() map[string]IncludedAttributes {
	res := make(map[string]IncludedAttributes)
	for _, included := range r.Included {
		res[included.Id] = included.Attributes
	}

	return res
}

func (r GetPoolResponse) baseTokenAttr() IncludedAttributes {
	return r.mappedIncAttr()[r.Data.Relationships.BaseToken.Data.Id]
}

type ohlcvResponse struct {
	Data struct {
		Attributes struct {
			OhlcvList [][6]float64 `json:"ohlcv_list"`
		} `json:"attributes"`
	} `json:"data"`
}

func (r ohlcvResponse) converted() (res [2][]float64) {
	for i := len(r.Data.Attributes.OhlcvList) - 1; i >= 0; i-- {
		res[0] = append(res[0], r.Data.Attributes.OhlcvList[i][0]) // timestamp
		res[1] = append(res[1], r.Data.Attributes.OhlcvList[i][4]) // close
	}

	return
}

var dexApiHeaders map[string]string
var dexApiUrl string

const cgProApiUrl = "https://pro-api.coingecko.com/api/v3"
const gtDexApiUrl = "https://api.geckoterminal.com/api/v2"
const keySuffix = "/key"
const onchainSuffix = "/onchain"
const searchPoolsSuffix = "/search/pools?network=ton&query=%s&include=base_token,quote_token,dex&page=1"
const getPoolSuffix = "/networks/ton/pools/%s?include=base_token"
const ohlcvSuffix = "/networks/ton/pools/%s/ohlcv/minute?aggregate=15"

const renderDirName = "render"

var msg = map[string]string{
	"start":                "Submit the token name for search",
	"incorrect_token_name": "Incorrect token name, try again",
	"pools_not_found":      "Pools not found, try again",
	"found_pools":          "Found pools:",
	"pool_short_info": `

%d) <b>%s</b> (on %s)
created: %s
market cap (fdv): $%s
liquidity: 💰 $%s
volume 24h: $%s
token price: 📈 $%.8f`,
	"pool_full_info": `
<b><a href="https://www.geckoterminal.com/ton/pools/%s">%s</a></b> | %s | %s

– Liquidity: 💰 $%s
– Volume 24h: $%s

– Token: <a href="https://tonviewer.com/%s?section=jetton">%s</a> (%s)
– Market cap (FDV): $%s
– Price: 📈 $%.8f
– Change 24h: %s%% %s`,
	"checked_at":      "\n\n<i>checked at %s</i>",
	"price_grow_icon": "⬆️",
	"price_fall_icon": "⬇️",
}

func init() {
	if os.Getenv("APP_ENV") != "production" {
		err := godotenv.Load()
		if err != nil {
			log.Fatal("Error loading .env file")
		}
	}

	if _, ok := os.LookupEnv("CLICKHOUSE_URL"); !ok {
		log.Fatal("Clickhouse url not provided")
	}

	if _, ok := os.LookupEnv("TELEGRAM_TOKEN"); !ok {
		log.Fatal("Telegram token not provided")
	}

	dexApiUrl = gtDexApiUrl
	if apiKeysString, ok := os.LookupEnv("CG_API_KEYS"); ok {
		apiKeys := strings.Split(apiKeysString, ",")
		for _, apiKey := range apiKeys {
			headers := map[string]string{"x-cg-pro-api-key": apiKey}
			if _, err := doRequest(http.MethodGet, cgProApiUrl+keySuffix, headers); err == nil {
				dexApiHeaders = headers
				dexApiUrl = cgProApiUrl + onchainSuffix
				break
			}
			time.Sleep(1000 * time.Millisecond)
		}
	}
}

func main() {
	mon, err := monitor.New(monitor.Config{
		URL: os.Getenv("CLICKHOUSE_URL"),
	})
	if err != nil {
		log.Fatal(err)
	}

	pref := tele.Settings{
		Token:   os.Getenv("TELEGRAM_TOKEN"),
		Poller:  &tele.LongPoller{Timeout: 10 * time.Second},
		OnError: mon.OnError(),
	}

	b, err := tele.NewBot(pref)
	if err != nil {
		log.Fatal(err)
	}

	b.Use(mon.Middleware())

	b.Handle("/start", func(c tele.Context) error {
		return c.Send(msg["start"])
	})

	b.Handle(tele.OnText, func(c tele.Context) error {
		valid, err := regexp.MatchString(`^[\da-zA-Z]{2,}$`, c.Text())
		if err != nil {
			return err
		}

		if valid == false {
			return c.Send(msg["incorrect_token_name"])
		}

		pools, err := getPools(c.Text())
		if err != nil {
			return err
		}

		if len(pools) == 0 {
			return c.Send(msg["pools_not_found"])
		}

		return c.Send(getPoolsMessage(pools))
	})

	b.Handle("\fpool", func(c tele.Context) error {
		poolAddress := c.Data()

		poolInfo, err := getPoolInfo(poolAddress)
		if err != nil {
			return err
		}

		poolTrades, err := getTrades(poolAddress)
		if err != nil {
			return err
		}

		chartTitle := fmt.Sprintf(
			"%s (%s)",
			poolInfo.Data.Attributes.Name,
			poolInfo.Data.Relationships.Dex.Data.Id,
		)
		chartFileName, err := renderTradesChart(poolTrades, renderDirName, chartTitle)
		if err != nil {
			return err
		}
		defer func(n string) {
			err := os.Remove(n)
			if err != nil {
				log.Println(err)
			}
		}(chartFileName)

		poolCreated, _ := time.Parse(time.RFC3339, poolInfo.Data.Attributes.PoolCreatedAt)
		tokenPrice, _ := strconv.ParseFloat(poolInfo.Data.Attributes.BaseTokenPriceUsd, 64)
		tokenPriceChange := poolInfo.Data.Attributes.PriceChangePercentage.H24
		tokenPriceChangeIcon := msg["price_grow_icon"]
		if tokenPriceChange[:1] == "-" {
			tokenPriceChangeIcon = msg["price_fall_icon"]
		}
		caption := fmt.Sprintf(
			msg["pool_full_info"]+msg["checked_at"],
			poolInfo.Data.Attributes.Address,
			poolInfo.Data.Attributes.Name,
			poolInfo.Data.Relationships.Dex.Data.Id,
			poolCreated.Format("2006-01-02 MST"),
			floatStringSeparate(poolInfo.Data.Attributes.ReserveInUsd, " ", true),
			floatStringSeparate(poolInfo.Data.Attributes.VolumeUsd.H24, " ", true),
			poolInfo.baseTokenAttr().Address,
			poolInfo.baseTokenAttr().Symbol,
			poolInfo.baseTokenAttr().Name,
			floatStringSeparate(poolInfo.Data.Attributes.FdvUsd, " ", true),
			tokenPrice,
			tokenPriceChange,
			tokenPriceChangeIcon,
			time.Now().UTC().Format("2006-01-02 15:04:05 MST"),
		)
		p := &tele.Photo{File: tele.FromDisk(chartFileName), Caption: caption}

		return c.SendAlbum(tele.Album{p}, &tele.SendOptions{ParseMode: tele.ModeHTML})
	})

	b.Start()
}

func getPoolsMessage(pools []Pool) (string, *tele.SendOptions, *tele.ReplyMarkup) {
	text := msg["found_pools"]
	menu := &tele.ReplyMarkup{}

	var rows []tele.Row

	for i, pool := range pools {
		price, _ := strconv.ParseFloat(pool.Attributes.BaseTokenPriceUsd, 64)
		created, _ := time.Parse(time.RFC3339, pool.Attributes.PoolCreatedAt)

		text = text + fmt.Sprintf(
			msg["pool_short_info"],
			i+1,
			pool.Attributes.Name,
			pool.Relationships.Dex.Data.Id,
			created.Format("2006-01-02 MST"),
			floatStringSeparate(pool.Attributes.FdvUsd, " ", true),
			floatStringSeparate(pool.Attributes.ReserveInUsd, " ", true),
			floatStringSeparate(pool.Attributes.VolumeUsd.H24, " ", true),
			price,
		)

		btn := menu.Data(
			fmt.Sprintf(
				"#%d %s (%s)",
				i+1,
				pool.Attributes.Name,
				pool.Relationships.Dex.Data.Id,
			),
			"pool",
			pool.Attributes.Address,
		)
		rows = append(rows, menu.Row(btn))
	}

	text = text + fmt.Sprintf(msg["checked_at"], time.Now().UTC().Format("2006-01-02 15:04:05 MST"))

	menu.Inline(rows...)

	return text, &tele.SendOptions{ParseMode: tele.ModeHTML}, menu
}

func getPools(token string) ([]Pool, error) {
	requestUrl := dexApiUrl + fmt.Sprintf(searchPoolsSuffix, token)
	responseBody, err := doRequest(http.MethodGet, requestUrl, dexApiHeaders)
	if err != nil {
		return nil, err
	}

	res := SearchPoolsResponse{}
	err = json.Unmarshal(responseBody, &res)
	if err != nil {
		return nil, err
	}

	return res.filtered(), nil
}

func getPoolInfo(address string) (res GetPoolResponse, err error) {
	requestUrl := dexApiUrl + fmt.Sprintf(getPoolSuffix, address)
	responseBody, err := doRequest(http.MethodGet, requestUrl, dexApiHeaders)
	if err != nil {
		return
	}

	err = json.Unmarshal(responseBody, &res)
	if err != nil {
		return
	}

	return
}

func getTrades(address string) ([2][]float64, error) {
	res := [2][]float64{}

	requestUrl := dexApiUrl + fmt.Sprintf(ohlcvSuffix, address)
	responseBody, err := doRequest(http.MethodGet, requestUrl, dexApiHeaders)
	if err != nil {
		return res, err
	}

	resp := ohlcvResponse{}
	err = json.Unmarshal(responseBody, &resp)
	if err != nil {
		return res, err
	}

	return resp.converted(), nil
}

func renderTradesChart(data [2][]float64, dir string, title string) (string, error) {
	graph := chart.Chart{
		Title: title,
		XAxis: chart.XAxis{
			ValueFormatter: func(v interface{}) string {
				if vf, isFloat := v.(float64); isFloat {
					d := time.Unix(int64(vf), 0)
					return fmt.Sprintf("%d/%d %d:%02d", d.Day(), d.Month(), d.Hour(), d.Minute())
				}
				return ""
			},
		},
		YAxis: chart.YAxis{
			ValueFormatter: func(v interface{}) string {
				if vf, isFloat := v.(float64); isFloat {
					return fmt.Sprintf("%.6f", vf)
				}
				return ""
			},
		},
		Series: []chart.Series{
			chart.ContinuousSeries{
				Style: chart.Style{
					StrokeWidth: 1.6,
					StrokeColor: chart.GetDefaultColor(0).WithAlpha(160),
					FillColor:   chart.GetDefaultColor(0).WithAlpha(20),
				},
				XValues: data[0],
				YValues: data[1],
			},
		},
	}

	buffer := bytes.NewBuffer([]byte{})
	if err := graph.Render(chart.PNG, buffer); err != nil {
		return "", err
	}

	f, err := os.CreateTemp(dir, "chart.*.png")
	if err != nil {
		return "", err
	}
	if _, err = f.Write(buffer.Bytes()); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}

	return f.Name(), nil
}

func doRequest(method string, url string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, errors.New(res.Status)
	}

	resBody, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	return resBody, nil
}

func prettyPrint(i interface{}) string {
	s, _ := json.MarshalIndent(i, "", "  ")
	return string(s)
}

func floatStringSeparate(fs string, sep string, removeFractionalPart bool) (res string) {
	start := strings.Index(fs, ".")
	if start == -1 {
		start = len(fs)
	}

	if removeFractionalPart == false {
		res = fs[start:]
	}

	var i int
	for i = start; i > 3; i -= 3 {
		res = sep + fs[i-3:i] + res
	}

	if i != 0 {
		res = fs[:i] + res
	}

	return
}
