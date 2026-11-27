package readmanga

import (
	"bytes"
	"fmt"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/cavaliergopher/grab/v3"
	"github.com/goware/urlx"

	"github.com/lirix360/ReadmangaGrabber/config"
	"github.com/lirix360/ReadmangaGrabber/data"
	"github.com/lirix360/ReadmangaGrabber/history"
	"github.com/lirix360/ReadmangaGrabber/pdf"
	"github.com/lirix360/ReadmangaGrabber/tools"
)

type ServersList []struct {
	Path string `json:"path"`
	Res  bool   `json:"res"`
}

func GetMangaInfo(mangaURL string) (data.MangaInfo, error) {
	var err error
	var mangaInfo data.MangaInfo

	pageBody, err := tools.GetPageCF(mangaURL)
	if err != nil {
		return mangaInfo, err
	}

	chaptersPage, err := goquery.NewDocumentFromReader(pageBody)
	if err != nil {
		return mangaInfo, err
	}

	origTitle := chaptersPage.Find(".original-name").Text()

	if origTitle == "" && chaptersPage.Find(".eng-name").Text() != "" {
		origTitle = chaptersPage.Find(".eng-name").Text()
	}

	if origTitle == "" {
		origTitle = chaptersPage.Find(".name").Text()
	}

	mangaInfo.TitleOrig = origTitle
	mangaInfo.TitleRu = chaptersPage.Find(".name").Text()

	return mangaInfo, nil
}

func GetChaptersList(mangaURL string) ([]data.ChaptersList, []data.RMTranslators, bool, string, error) {
	var err error
	var chaptersList []data.ChaptersList
	var transList []data.RMTranslators
	var userHash string

	isMtr := false

	pageBody, err := tools.GetPageCF(mangaURL)
	if err != nil {
		return chaptersList, transList, isMtr, "", err
	}

	var buf bytes.Buffer
	tee := io.TeeReader(pageBody, &buf)

	chaptersPage, err := goquery.NewDocumentFromReader(tee)
	if err != nil {
		return chaptersList, transList, isMtr, "", err
	}

	if chaptersPage.Find(".mtr-message").Length() > 0 {
		isMtr = true
	}

	chaptersPage.Find(".chapters a.chapter-link").Each(func(i int, s *goquery.Selection) {
		href, _ := s.Attr("href")
		path := strings.Split(strings.Trim(href, "/"), "/")
		if len(path) < 3 {
			return
		}

		chapter := data.ChaptersList{
			Title: strings.Trim(s.Text(), "\n "),
			Path:  path[1] + "/" + strings.Split(path[2], "?")[0],
		}

		chaptersList = append(chaptersList, chapter)
	})

	// MM
	bufStr := new(strings.Builder)
	_, err = io.Copy(bufStr, &buf)
	if err != nil {
		return chaptersList, transList, isMtr, "", err
	}

	dataUH := regexp.MustCompile(`window.user_hash = '.+';`)
	userHash = strings.Trim(dataUH.FindString(bufStr.String()), "window.user_hash = ';")

	// RM
	chaptersPage.Find("#translation > option").Each(func(i int, s *goquery.Selection) {
		trID, _ := s.Attr("value")
		trName := s.Text()

		trans := data.RMTranslators{
			ID:   trID,
			Name: trName,
		}

		transList = append(transList, trans)
	})

	// MM
	chaptersPage.Find(".translator-selection-item").Each(func(i int, s *goquery.Selection) {
		trID, _ := s.Attr("id")
		trID = strings.Trim(trID, "tr-")
		trName := s.Find(".translator-selection-name").Text()

		trans := data.RMTranslators{
			ID:   trID,
			Name: trName,
		}

		transList = append(transList, trans)
	})

	return tools.ReverseList(chaptersList), transList, isMtr, userHash, nil
}

func DownloadManga(downData data.DownloadOpts) (retErr error) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("Паника при скачивании", slog.Any("Message", rec))
			data.WSChan <- data.WSData{
				Cmd: "updateLog",
				Payload: map[string]interface{}{
					"type": "err",
					"text": fmt.Sprintf("-- Внутренняя ошибка: %v", rec),
				},
			}
			retErr = fmt.Errorf("panic: %v", rec)
		}
	}()

	var err error
	var chaptersList []data.ChaptersList
	var saveChapters []string
	savedFilesByVol := make(map[string][]string)

	switch downData.Type {
	case "all":
		chaptersList, _, _, _, err = GetChaptersList(downData.MangaURL)
		if err != nil {
			slog.Error(
				"Ошибка при получении списка глав",
				slog.String("Message", err.Error()),
			)
			return err
		}
		time.Sleep(1 * time.Second)
	case "chapters":
		chaptersRaw := strings.Split(strings.Trim(downData.Chapters, "[] \""), "\",\"")
		for _, ch := range chaptersRaw {
			chapter := data.ChaptersList{
				Path: ch,
			}
			chaptersList = append(chaptersList, chapter)
		}
	}

	chaptersTotal := len(chaptersList)
	chaptersCur := 0

	data.WSChan <- data.WSData{
		Cmd: "initProgress",
		Payload: map[string]interface{}{
			"valNow": 0,
			"valMax": chaptersTotal,
			"width":  0,
		},
	}

	for _, chapter := range chaptersList {
		volume := strings.Split(chapter.Path, "/")[0]

		chSavedFiles, err := DownloadChapter(downData, chapter)
		if err != nil {
			if err.Error() == "noauth" {
				data.WSChan <- data.WSData{
					Cmd: "authErr",
					Payload: map[string]interface{}{
						"type": "err",
						"text": "Для скачивания указанной манги необходимо авторизаваться на сайте!",
					},
				}

				return nil
			} else {
				data.WSChan <- data.WSData{
					Cmd: "updateLog",
					Payload: map[string]interface{}{
						"type": "err",
						"text": "-- Ошибка при скачивании главы:" + err.Error(),
					},
				}
			}
		}

		savedFilesByVol[volume] = append(savedFilesByVol[volume], chSavedFiles...)

		chaptersCur++

		saveChapters = append(saveChapters, chapter.Path)

		time.Sleep(time.Duration(config.Cfg.Readmanga.TimeoutChapter) * time.Millisecond)

		data.WSChan <- data.WSData{
			Cmd: "updateProgress",
			Payload: map[string]interface{}{
				"valNow": chaptersCur,
				"width":  tools.GetPercent(chaptersCur, chaptersTotal),
			},
		}
	}

	chapterPath := path.Join(config.Cfg.Savepath, downData.SavePath)

	if downData.PDFvol == "1" {
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "std",
				"text": "Создаю PDF для томов",
			},
		}

		pdf.CreateVolPDF(chapterPath, savedFilesByVol, downData.Del)
	}

	if downData.PDFall == "1" {
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "std",
				"text": "Создаю PDF для манги",
			},
		}

		pdf.CreateMangaPdf(chapterPath, savedFilesByVol, downData.Del)
	}

	mangaID := tools.GetMD5(downData.MangaURL)
	history.SaveHistory(mangaID, saveChapters)

	data.WSChan <- data.WSData{
		Cmd: "downloadComplete",
		Payload: map[string]interface{}{
			"text": "Скачивание завершено!",
		},
	}

	return nil
}

func DownloadChapter(downData data.DownloadOpts, curChapter data.ChaptersList) ([]string, error) {
	var err error

	data.WSChan <- data.WSData{
		Cmd: "updateLog",
		Payload: map[string]interface{}{
			"type": "std",
			"text": "Скачиваю главу: " + curChapter.Path,
		},
	}

	chapterURL := strings.TrimRight(downData.MangaURL, "/") + "/" + curChapter.Path

	var imageLinks []string

	ptOpt := ""
	mtrOpt := ""
	uhOpt := ""

	if downData.Mtr {
		mtrOpt = "?mtr=1"
	}

	if downData.UserHash != "" {
		if mtrOpt != "" {
			uhOpt = "&"
		} else {
			uhOpt = "?"
		}

		uhOpt = uhOpt + "d=" + downData.UserHash
	}

	if downData.PrefTrans != "" {
		if mtrOpt != "" || uhOpt != "" {
			ptOpt = "&"
		} else {
			ptOpt = "?"
		}

		ptOpt = ptOpt + "tran=" + downData.PrefTrans
	}

	page, err := tools.GetPageCF(chapterURL + mtrOpt + uhOpt + ptOpt)
	if err != nil {
		slog.Error(
			"Ошибка при получении страниц",
			slog.String("Message", err.Error()),
		)
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "err",
				"text": "-- Ошибка при получении страниц:" + err.Error(),
			},
		}
		return nil, err
	}

	pageBody, err := io.ReadAll(page)
	if err != nil {
		slog.Error(
			"Ошибка при получении страниц",
			slog.String("Message", err.Error()),
		)
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "err",
				"text": "-- Ошибка при получении страниц:" + err.Error(),
			},
		}
		return nil, err
	}

	chapterPage, err := goquery.NewDocumentFromReader(bytes.NewReader(pageBody))
	if err != nil {
		return nil, err
	}

	if chapterPage.Find(".auth-page .alert").Text() != "" {
		return nil, errors.New("noauth")
	}

	imageLinks, srvList, perr := ParseReaderData(string(pageBody))
	if perr != nil {
		tools.SavePage(string(pageBody))
		slog.Error(
			"Не удалось разобрать страницу главы (html сохранён в saved.html)",
			slog.String("Message", perr.Error()),
		)
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "err",
				"text": "-- Не удалось разобрать страницу главы: " + perr.Error() + " (страница сохранена в saved.html)",
			},
		}
		return nil, perr
	}

	chapterPath := path.Join(config.Cfg.Savepath, downData.SavePath, curChapter.Path)

	if _, err := os.Stat(chapterPath); os.IsNotExist(err) {
		os.MkdirAll(chapterPath, 0755)
	}

	var savedFiles []string

	for _, imgURL := range imageLinks {
		fileName, err := DlImage(imgURL, chapterPath, chapterURL, srvList, 0)
		if err != nil {
			data.WSChan <- data.WSData{
				Cmd: "updateLog",
				Payload: map[string]interface{}{
					"type": "err",
					"text": "-- Ошибка при скачивании страницы (" + imgURL + "):" + err.Error(),
				},
			}
			continue
		}

		savedFiles = append(savedFiles, fileName)

		time.Sleep(time.Duration(config.Cfg.Readmanga.TimeoutImage) * time.Millisecond)
	}

	if downData.CBZ == "1" {
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "std",
				"text": "- Создаю CBZ для главы",
			},
		}

		tools.CreateCBZ(chapterPath)
	}

	if downData.PDFch == "1" {
		data.WSChan <- data.WSData{
			Cmd: "updateLog",
			Payload: map[string]interface{}{
				"type": "std",
				"text": "- Создаю PDF для главы",
			},
		}

		pdf.CreatePDF(chapterPath, savedFiles)
	}

	if downData.PDFvol != "1" && downData.PDFall != "1" && downData.Del == "1" {
		err := os.RemoveAll(chapterPath)
		if err != nil {
			slog.Error(
				"Ошибка при удалении файлов",
				slog.String("Message", err.Error()),
			)
		}
	}

	return savedFiles, nil
}

var readerMarkRe = regexp.MustCompile(`rm_h\.\w*[rR]eader\w*\(`)

// extractArrays возвращает все массивы верхнего уровня ([...]) после позиции start
// (с учётом вложенности и строк в кавычках).
func extractArrays(src string, start int) []string {
	var res []string

	for i := start; i < len(src); i++ {
		if src[i] != '[' {
			continue
		}

		depth := 0
		var quote byte
		end := -1

	scan:
		for j := i; j < len(src); j++ {
			c := src[j]

			if quote != 0 {
				if c == '\\' {
					j++
				} else if c == quote {
					quote = 0
				}
				continue
			}

			switch c {
			case '"', '\'':
				quote = c
			case '[':
				depth++
			case ']':
				depth--
				if depth == 0 {
					end = j
					break scan
				}
			}
		}

		if end == -1 {
			break
		}

		res = append(res, src[i:end+1])
		i = end

		if len(res) >= 6 {
			break
		}
	}

	return res
}

func jsonLoose(raw string, v interface{}) error {
	if err := json.Unmarshal([]byte(raw), v); err == nil {
		return nil
	}

	return json.Unmarshal([]byte(strings.ReplaceAll(raw, "'", "\"")), v)
}

// ParseReaderData достаёт из html страницы главы список ссылок на картинки и список серверов.
// Не паникует, если формат страницы изменился, а возвращает ошибку.
func ParseReaderData(page string) ([]string, ServersList, error) {
	var imageLinks []string
	srvList := ServersList{}

	loc := readerMarkRe.FindStringIndex(page)
	if loc == nil {
		if strings.Contains(page, "cf-browser-verification") || strings.Contains(page, "Just a moment") {
			return nil, srvList, errors.New("сайт вернул проверку Cloudflare (обновите cookies, включая cf_clearance, или смените VPN)")
		}
		return nil, srvList, errors.New("на странице не найден блок инициализации читалки (rm_h.reader...)")
	}

	arrays := extractArrays(page, loc[1])

	imagesIdx := -1

	for idx, arr := range arrays {
		var parts [][]interface{}
		if err := jsonLoose(arr, &parts); err != nil || len(parts) == 0 {
			continue
		}

		var links []string

		for _, p := range parts {
			if len(p) < 3 {
				continue
			}

			host, ok1 := p[0].(string)
			pth, ok2 := p[2].(string)
			if !ok1 || !ok2 {
				continue
			}

			links = append(links, host+pth)
		}

		if len(links) > 0 {
			imageLinks = links
			imagesIdx = idx
			break
		}
	}

	if len(imageLinks) == 0 {
		return nil, srvList, errors.New("не удалось найти список картинок в блоке читалки (формат страницы изменился?)")
	}

	for _, arr := range arrays[imagesIdx+1:] {
		var tmp ServersList
		if err := jsonLoose(arr, &tmp); err == nil && len(tmp) > 0 {
			srvList = tmp
			break
		}
	}

	return imageLinks, srvList, nil
}

func newImageHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}

	if config.Cfg.Proxy.Use.Readmanga {
		proxyURL, err := url.Parse(config.Cfg.Proxy.Type + "://" + config.Cfg.Proxy.Addr + ":" + config.Cfg.Proxy.Port)
		if err == nil {
			transport.Proxy = http.ProxyURL(proxyURL)
		}
	}

	return &http.Client{
		Transport: transport,
		Timeout:   90 * time.Second,
	}
}

func DlImage(imgURL, chapterPath, refURL string, srvList ServersList, retry int) (string, error) {
	maxRetry := 5

	if retry > 0 {
		slog.Warn(
			"Повторная попытка",
			slog.Int("Message", retry),
		)
	}

	retryOrFail := func(nextURL string, cause error) (string, error) {
		slog.Error(
			"Ошибка при скачивании страницы",
			slog.String("Message", cause.Error()),
		)
		if retry >= maxRetry {
			return "", cause
		}
		time.Sleep(time.Duration(config.Cfg.Readmanga.TimeoutImage) * time.Millisecond)
		return DlImage(nextURL, chapterPath, refURL, srvList, retry+1)
	}

	client := grab.NewClient()
	client.UserAgent = config.Cfg.UserAgent
	client.HTTPClient = newImageHTTPClient()

	imgParsed, _ := urlx.Parse(imgURL)
	if imgParsed != nil {
		host, _, _ := urlx.SplitHostPort(imgParsed)
		if host == "one-way.work" || strings.HasSuffix(host, ".one-way.work") {
			imgURL = strings.Split(imgURL, "?")[0]
		}
	}

	req, err := grab.NewRequest(chapterPath, imgURL)
	if err != nil {
		return retryOrFail(imgURL, err)
	}

	if refParsed, perr := url.Parse(refURL); perr == nil && refParsed.Host != "" {
		req.HTTPRequest.Header.Set("Referer", refParsed.Scheme+"://"+refParsed.Host+"/")
	}
	req.HTTPRequest.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")

	resp := client.Do(req)
	if respErr := resp.Err(); respErr != nil {
		if resp.HTTPResponse != nil {
			switch resp.HTTPResponse.StatusCode {
			case 404:
				return retryOrFail(GetServer(imgURL, srvList), respErr)
			case 300:
				return retryOrFail(nextVariant(imgURL, resp.HTTPResponse, retry), respErr)
			}
		}
		return retryOrFail(imgURL, respErr)
	}

	return resp.Filename, nil
}

// nextVariant подбирает другой адрес картинки после ответа 300 Multiple Choices:
// сначала Location из ответа, затем адрес без параметров, затем без суффикса _res.jpg.
func nextVariant(imgURL string, resp *http.Response, retry int) string {
	if loc := resp.Header.Get("Location"); loc != "" && retry == 0 {
		if base, err := url.Parse(imgURL); err == nil {
			if next, err := base.Parse(loc); err == nil {
				return next.String()
			}
		}
	}

	noQuery := strings.Split(imgURL, "?")[0]

	if noQuery != imgURL {
		return noQuery
	}

	if strings.HasSuffix(noQuery, "_res.jpg") {
		return strings.TrimSuffix(noQuery, "_res.jpg")
	}

	return imgURL
}

// GetServer подменяет хост картинки на другой сервер из списка. Если альтернатив нет, возвращает исходный адрес.
func GetServer(imgURL string, srvList ServersList) string {
	srcUrl, err := urlx.Parse(imgURL)
	if err != nil {
		return imgURL
	}

	servers := []string{}

	for _, s := range srvList {
		newUrl, err := urlx.Parse(s.Path)
		if err != nil || newUrl.Host == "" {
			continue
		}

		if newUrl.Host != srcUrl.Host {
			servers = append(servers, newUrl.Host)
		}
	}

	if len(servers) == 0 {
		return imgURL
	}

	srcUrl.Host = servers[rand.Intn(len(servers))]

	return srcUrl.String()
}
