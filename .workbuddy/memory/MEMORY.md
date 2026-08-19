# quant-engine-go 项目记忆

## 项目性质
Go 量化交易引擎，OKX 永续合约，MR均值回归策略(5m入场+1H方向+4H regime)。

## 关键架构
- signal/signal.go: EvaluateMTF 是核心信号函数(做空regime∈{bull,bear}+dev>3×ATR+RSI>60+ATR≥0.15%;做多trend1H<0+dev<-4×ATR+RSI<25+ATR≥0.20%;SL=8×ATR/TP=10×ATR,clamp见代码v1.30注释)

## 代码反驳点(2026-08-15 深读代码纠正,推翻上一条MEMORY的若干事实)
- 做空regime: 代码signal.go:1036实际是 `regime=="range"` 才做空(不是bull/bear!注释900-901行说反了)。做空还要求recentUp(1H向上),range+recentUp本身有张力。做空共9道过滤(dev+RSI+ATR+recentUp+regime+atrMin+ShortTrendBan+DropGuard+surge)
- longRFMA: signal.go:1183默认开启(`!= "0"`),条件是 refPrice>prevClose(本根bar在涨),不是"EMA走平"。代码里无emaNow>=emaPrev判断。之前AI"EMA走平砍光做多→MR本质逆势"结论基于伪实验
- 回测评分器 liqScoreAt(cmd/backtest:797) 与实盘 CheckProfitProtection(executor.go:1723)是两套不同代码,但差异分两类(用户2026-08-16澄清):
  · 【数据约束,非代码烂】实盘obi因子(RealtimeOBI,engine.go:2314有真实盘口赋值)在回测测不了——回测拿不到历史逐笔盘口快照,只能用vol(根量/近5根均量)近似。cmd/backtest:916注释明确承认"结构性局限,保留作为OBI代理"
  · 【可对齐的历史遗留】underwater触发条件不同(回测=破近3根低点,实盘=RealtimeMom<0)、wTime=0、devRecover已删(v1.34.79对齐)。这些与盘口无关,作者在逐步对齐
  → 真正风险:实盘obiTerm权重15是整套评分器唯一回测验证不了的因子,属"回测盲区",靠实盘小资金+测量期打日志观察
- scanCycle(engine.go:731): 满仓(totalActive>=dynamicMaxPos)直接return不扫新信号。实盘信号少主因是满仓占位非生成少;回测无此限制,回测197笔与实盘8-12笔/天不可比
- signal/external.go: 外部信号(资金费率/OI/鲸鱼)已全部禁用(回测无alpha)
- engine/regime.go: 4H K线+ADX>25判bull/bear,否则range
- engine/engine.go: scanCycle分批扫描,满仓或余额<$0.5停止扫新信号
- scripts/: 160+回测脚本,mr_indicators.py是共用指标库(对齐Go实现)

## 回测环境
- managed python venv: C:\Users\YOULI\.workbuddy\binaries\python\envs\default (numpy已装)
- .cache_5m_60d.json(410币×60天,302MB)用json.load会MemoryError,改用.cache_5m_big.json(391币×14天)
- fetch_ohlcv.py 拉数据,令牌桶限速9req/s,走代理127.0.0.1:7890

## 已验证的事实(2026-08-02诊断)
- 历史日均信号486个(做空177+做多309),不缺信号;实盘少是运行机制问题
- 信号质量PF仅1.09,SL<3%低波动币组PF0.86亏损应过滤
- 做空regime关不严(bear占47%),真瓶颈是dev+RSI两关

## 方向判断(2026-08-15,看完bmnr-adb会话导出)
- 路A(趋势跟随5m)已证伪死亡并回退,signal.go回到纯MR+水下因子U=20
- 回测基准:197笔 PF1.88 总129.6% 回撤22% 做多102%/做空8.6% 评分器平141
- 30组合权重网格扫描"PF不降且信号量变化"候选=0 → 参数已到天花板,别再调参抠被套
- "被套"分三类:①接飞刀(MR本质治不了,除非换策略)②横盘磨单(可缩短超时但降PF)③假突破(可加盘口/OI因子但要写数据层)
- 信号量:回测器实际只扫157币=5.6笔/天,423币外推8-12笔/天;做空被双层过滤砍到~1笔/天
- 用户已接受"被套没办法"(选D方案),但仍纠结信号量少。两者其实矛盾:过滤严→少被套但少信号
- 结论:MR框架内继续抠是沉没成本。破局要么放大资金/币种稀释方差,要么换策略类型,要么靠仓位管理扛被套而非追求不被套
