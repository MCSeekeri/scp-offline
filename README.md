# SCP 离线计划

> 没有假惺惺的告别。没有留下任何数据。没有任何的反应时间。服务器续费到期，自动关闭。公司破产并彻底注销。Wikidot 不需要赔偿，用户条款里已经把它的责任抛的干干净净。数万个页面就此不翼而飞，像是被泥头车创进异世界那样无影无踪。\
> -- [新世纪维基农场：终，又名宇宙史大结局](https://scp-wiki-cn.wikidot.com/the-end-of-wikidolion)

SCP 离线计划是一个致力于使用现代互联网存档手段，提供易阅的 SCP Wikidot 完整存档的项目。\
与其他同类项目不同的是，我们侧重于提供一份可直接打开阅览的网站存档，而非每一个页面的 FTML 源代码。

抓取层由 Go 编写的 `scpcrawl` 完成，输出标准 WARC；最终由 [openZIM](https://github.com/openzim) 的 `warc2zim` 转为可在 Kiwix 中离线阅读的 ZIM。

## 抓取与打包流程

要求：

- Go 1.27+
- `ffmpeg` / `ffprobe`
- [warc2zim](https://github.com/openzim/warc2zim)

```bash
go build ./cmd/scpcrawl

./scpcrawl crawl -data ./data

./scpcrawl status -data ./data

./scpcrawl optimize -data ./data

warc2zim ./data/zim-warcs \
  -u https://scp-wiki-cn.wikidot.com/ \
  --name scp-wiki-cn \
  --title "SCP 基金会 中文分部 Wiki" \
  --description "SCP 基金会中文分部数据存档" \
  --creator "MCSeekeri" --publisher "MCSeekeri" --lang zh \
  --custom-css ./custom.css
```

### Go 重写流水线

```bash
go build ./cmd/scprewrite

./scprewrite -input ./data/zim-warcs -spool ./data/spool-go \
  -title "SCP 基金会 中文分部 Wiki" \
  -description "SCP 基金会中文分部数据存档" \
  -creator "MCSeekeri" -publisher "MCSeekeri" -lang zh \
  -custom-css=true -workers 12

# 2) 使用 Python libzim 打包
python scripts/pack_spool.py ./data/spool-go ./data/zim-go \
  --zim-file scp-wiki-cn.zim --custom-css ./custom.css --overwrite
```
