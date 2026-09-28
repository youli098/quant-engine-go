const { createApp, ref, reactive, computed, onMounted, onUnmounted, nextTick, watch } = Vue;
const { ElMessage, ElMessageBox } = ElementPlus;

// 创建Vue应用
const app = createApp({
    setup() {
        // 当前页面
        const activeTab = ref('dashboard');
        
        // WebSocket连接
        let ws = null;
        const wsConnected = ref(false);
        
        // 交易对列表（将从API获取）
        const symbols = ref([
            'BTC-USDT', 'ETH-USDT', 'SOL-USDT', 'XRP-USDT', 'DOGE-USDT',
            'ADA-USDT', 'AVAX-USDT', 'DOT-USDT', 'LINK-USDT', 'MATIC-USDT',
            'UNI-USDT', 'ATOM-USDT', 'LTC-USDT', 'ETC-USDT', 'FIL-USDT',
            'NEAR-USDT', 'APT-USDT', 'ARB-USDT', 'OP-USDT', 'SUI-USDT',
            'SEI-USDT', 'PEPE-USDT', 'WIF-USDT', 'BONK-USDT', 'FET-USDT',
            'RNDR-USDT', 'INJ-USDT', 'TIA-USDT', 'JUP-USDT', 'ORDI-USDT',
            'BCH-USDT', 'OKB-USDT', 'TON-USDT', 'TRX-USDT', 'SHIB-USDT',
            'AAVE-USDT', 'MKR-USDT', 'CRV-USDT', 'SNX-USDT', 'COMP-USDT',
            'DYDX-USDT', 'GMX-USDT', 'PENDLE-USDT', 'ENA-USDT', 'W-USDT',
            'NOT-USDT', 'STX-USDT', 'IMX-USDT'
        ]);
        const selectedSymbol = ref('BTC-USDT');
        const selectedStrategy = ref('SMA_Cross');
        const chartInterval = ref('1D');
        const chartIndicators = ref(['ma', 'volume']);
        const logFilter = ref('all');
        const symbolSearch = ref('');
        const marketType = ref(localStorage.getItem('marketType') || 'spot'); // 从localStorage恢复
        
        // 首次设置弹窗
        const showSetup = ref(false);
        const setupLoading = ref(false);
        const setupError = ref('');
        const setupForm = ref({
            realApiKey: '',
            realSecretKey: '',
            realPassphrase: '',
            demoApiKey: '',
            demoSecretKey: '',
            demoPassphrase: ''
        });
        
        // 搜索过滤后的交易对列表
        const filteredSymbols = computed(() => {
            if (!symbolSearch.value) return symbols.value;
            const search = symbolSearch.value.toUpperCase();
            return symbols.value.filter(s => s.toUpperCase().includes(search));
        });
        
        // 加���状态
        const backtesting = ref(false);
        const trading = ref(false);
        const loading = ref(false);
        const pageLoading = ref(false);  // 全局页面加载中
        
        // 价格数据 - 使用 computed 自动从 realtimePrices 派生，无需手动同步
        const currentPrice = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.price : 0;
        });
        const priceChange = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.change_pct : 0;
        });
        const priceChangeAmount = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? (t.price - t.open_24h) : 0;
        });
        const openPrice = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.open_24h : 0;
        });
        const highPrice = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.high_24h : 0;
        });
        const lowPrice = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.low_24h : 0;
        });
        const volume = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.volume_24h : 0;
        });
        const turnover = computed(() => {
            const t = realtimePrices.value[selectedSymbol.value];
            return t ? t.turnover_24h : 0;
        });
        
        // 实时价格缓存
        const realtimePrices = ref({});
        
        // 历史数据
        const historicalData = ref([]);
        
        // 策略列表
        const strategies = ref([
            { name: 'SMA_Cross', icon: '📈', description: '均线交叉策略 - 5日均线上穿20日均线买入' },
            { name: 'MACD', icon: '📊', description: 'MACD策略 - MACD线上穿信号线买入' },
            { name: 'RSI', icon: '📉', description: 'RSI策略 - RSI低于30超卖买入' }
        ]);
        
        // 交易表单
        const tradeForm = reactive({
            symbol: 'BTC-USDT',
            side: 'buy',
            orderType: 'market',
            quantity: '',
            price: ''
        });
        
        // 回测表单
        const backtestForm = reactive({
            symbol: 'BTC-USDT',
            strategy: 'SMA_Cross',
            capital: 10000
        });
        
        // 投资组合
        const portfolio = reactive({
            total_equity: 0,
            trading_equity: 0,
            funding_equity: 0,
            cash: 0,
            market_value: 0,
            total_return: 0,
            positions: []
        });
        
        const holdings = ref([]);
        
        // 账户管理
        const accountInfo = reactive({
            totalEq: 0,
            availEq: 0,
            frozenEq: 0,
            positionCount: 0
        });
        const accountDetails = ref([]);
        const accountPositions = ref([]);
        const pendingOrders = ref([]);
        const transferForm = ref({ amount: '', direction: 'funding_to_trading' });
        const transferLoading = ref(false);
        const sellAllLoading = ref(false);
        
        // 自动交易
        const autoTrade = reactive({
            running: false,
            restarting: false,
            mode: 'demo',  // 默认OKX模拟盘模式（模拟资金，真实API）
            realtime: true,
            tradeType: 'spot',  // 'spot' 或 'contract'
            leverage: '10',     // 合约杠杆倍数
            leverageOptions: [
                { label: '1x (最低风险)', value: '1' },
                { label: '2x', value: '2' },
                { label: '3x', value: '3' },
                { label: '5x', value: '5' },
                { label: '10x (默认)', value: '10' },
                { label: '20x', value: '20' },
                { label: '50x (高风险)', value: '50' },
                { label: '动态自适应', value: 'auto' }
            ],
            marginMode: 'cross', // 保证金模式
            balance: 0,  // 自动同步OKX余额
            totalEquity: 0,  // 引擎总资产（含持仓浮动盈亏）
            symbols: JSON.parse(localStorage.getItem('autoTradeSymbols') || '[]'),  // 从localStorage恢复，避免刷新丢失全选
            scanAll: false,  // [2026-09-03] 全选按钮置true=扫描全部模型合格币(否则默认取PF前200)
            selectedCategories: [],  // 选中的分类: ['hot', 'meme'] 可多选
            maxPositions: 5,
            riskPerTrade: 5,
            scanInterval: 120,
            pnl: 0,
            trades: 0,
            winRate: 0,
            recentTrades: [],
            positions: {},
            contractPositions: {},  // 合约持仓
            contractPnl: 0,
            contractTrades: 0,
            contractWinRate: 0,
            scanResults: [],
            monitoredSymbols: 0,
            activeSignals: 0,
            lastScanTime: '未扫描',
            regime: { dominant: 'unknown', detail: {}, total: 0 },
            tradeLog: []
        });

        // 回测稳赚币（cmd/coin_picker 用与线上同一信号代码回测生成，
        // 从 /smart_coins.json 读取；判据: 笔数≥20 全样本PF≥1.2 三段WF全>1）
        const smartCoins = ref([]);       // [{symbol, n, pf, win_rate, mean, seg_pf, ...}]
        const smartCoinsMeta = ref({});   // {generated_at, data_window, criteria}

        // 系统监控数据
        const monitor = reactive({
            ws: { connections: 0, clients: 0, cached_symbols: 0 },
            engine: { running: false, signals: 0, contract_positions: 0, ws_history_symbols: 0 },
            cache: { okx_cache: 0 },
            latency: { ws: 0, rest: 0 },
            latencyHistory: { ws: [], rest: [] }  // 近60秒延迟数据
        });
        
        // ML监控数据 (与 /api/ml/stats 后端返回对齐)
        const mlStats = reactive({
            ml_enabled: false,
            model: 'none',
            feature_count: 0,
            num_class: 0,
            threshold_long: 0,
            threshold_short: 0,
            threshold_hold: 0,
            signal_count: 0,
            hold_count: 0,
            pass_rate: 0,
            last_dir: '',
            last_conf: 0,
            trade_total: 0,
            trade_wins: 0,
            trade_losses: 0,
            trade_win_rate: '0.0',
            trade_pnl_pct: '0.00'
        });
        
        // 合约币种搜索
        const contractSymbolSearch = ref('');
        const filteredContractSymbols = computed(() => {
            const keyword = contractSymbolSearch.value.toUpperCase().trim();
            if (!keyword) return [];
            return symbols.value.filter(s => {
                const name = s.replace('-USDT-SWAP', '').replace('-USDT', '').toUpperCase();
                return name.includes(keyword) || s.toUpperCase().includes(keyword);
            }).sort((a, b) => {
                // 精确匹配排前面
                const aName = a.replace('-USDT-SWAP', '').replace('-USDT', '');
                const bName = b.replace('-USDT-SWAP', '').replace('-USDT', '');
                const aExact = aName === keyword ? 0 : 1;
                const bExact = bName === keyword ? 0 : 1;
                return aExact - bExact;
            });
        });
        
        // 切换币种选中状态
        function toggleSymbol(sym) {
            const idx = autoTrade.symbols.indexOf(sym);
            if (idx >= 0) {
                autoTrade.symbols.splice(idx, 1);
            } else {
                autoTrade.symbols.push(sym);
            }
            onAutoTradeSymbolsChange(autoTrade.symbols);
        }
        
        // 移除已选币种
        function removeSymbol(sym) {
            const idx = autoTrade.symbols.indexOf(sym);
            if (idx >= 0) {
                autoTrade.symbols.splice(idx, 1);
                onAutoTradeSymbolsChange(autoTrade.symbols);
            }
        }

        // 交易历史（手动交易页面用）
        const tradeHistory = ref([]);

        // 交易记录（SQLite持久化，交易记录页用）
        const tradeHistoryRecords = ref([]);
        const tradeStats = ref({ total_trades: 0, winning_trades: 0, win_rate: 0, total_pnl: 0, avg_pnl: 0 });
        const tradeAnalysis = ref(null);
        const equityChartRef = ref(null);
        let tradeHistoryPollTimer = null;

        // 回测结果
        const backtestResult = ref(null);
        
        // 日志
        const logs = ref([]);
        
        // 最近日志（只显示最新的10条）
        const recentLogs = computed(() => logs.value.slice(0, 10));
        
        // 过滤后的日志
        const filteredLogs = computed(() => {
            if (logFilter.value === 'all') return logs.value;
            return logs.value.filter(log => log.level === logFilter.value);
        });
        
        // 图表引用
        const klineChart = ref(null);
        const indicatorChart = ref(null);
        const equityChart = ref(null);
        const detailedEquityChart = ref(null);
        const portfolioChart = ref(null);
        
        // 图表实例
        let klineInstance = null;
        let indicatorInstance = null;
        let equityInstance = null;
        let detailedEquityInstance = null;
        let portfolioInstance = null;
        
        // K线图锁定标志 - 切换时间段时防止自动刷新
        let klineLocked = false;
        
        // API基础URL - 自动适配当前主机和端口，支持跨网络访问
        const API_BASE = window.location.origin;
        
        // 计算均线
        function calculateMA(data, dayCount) {
            const result = [];
            for (let i = 0; i < data.length; i++) {
                if (i < dayCount - 1) {
                    result.push('-');
                    continue;
                }
                let sum = 0;
                for (let j = 0; j < dayCount; j++) {
                    sum += data[i - j][1];
                }
                result.push(parseFloat(sum / dayCount).toFixed(2));
            }
            return result;
        }
        
        // 计算MACD
        function calculateMACD(data) {
            const closes = data.map(d => d[1]);
            const ema12 = calculateEMA(closes, 12);
            const ema26 = calculateEMA(closes, 26);
            
            const dif = ema12.map((v, i) => v - ema26[i]);
            const dea = calculateEMA(dif, 9);
            const macd = dif.map((v, i) => (v - dea[i]) * 2);
            
            return { dif, dea, macd };
        }
        
        function calculateEMA(data, period) {
            const k = 2 / (period + 1);
            const ema = [data[0]];
            
            for (let i = 1; i < data.length; i++) {
                ema.push(data[i] * k + ema[i - 1] * (1 - k));
            }
            
            return ema;
        }
        
        // 初始化K线图
        function initKlineChart() {
            console.log('initKlineChart called');
            console.log('klineChart.value:', klineChart.value);
            console.log('historicalData.value length:', historicalData.value.length);
            
            if (!klineChart.value) {
                console.error('klineChart.value is null - chart container not ready');
                addLog('error', 'K线图容器未准备好');
                return;
            }
            
            if (historicalData.value.length === 0) {
                console.error('historicalData is empty');
                addLog('error', '历史数据为空');
                return;
            }
            
            if (klineInstance) {
                klineInstance.dispose();
            }
            
            klineInstance = echarts.init(klineChart.value);
            
            const data = historicalData.value;
            const dates = data.map(d => d.timestamp);
            const ohlc = data.map(d => [d.open, d.close, d.low, d.high]);
            const volumes = data.map(d => d.volume);
            
            const ma5 = calculateMA(ohlc, 5);
            const ma20 = calculateMA(ohlc, 20);
            
            const series = [
                {
                    name: 'K线',
                    type: 'candlestick',
                    data: ohlc,
                    itemStyle: {
                        color: '#3fb950',
                        color0: '#f85149',
                        borderColor: '#3fb950',
                        borderColor0: '#f85149'
                    }
                }
            ];
            
            if (chartIndicators.value.includes('ma')) {
                series.push({
                    name: 'MA5',
                    type: 'line',
                    data: ma5,
                    smooth: true,
                    lineStyle: { color: '#d29922', width: 1 },
                    symbol: 'none'
                });
                series.push({
                    name: 'MA20',
                    type: 'line',
                    data: ma20,
                    smooth: true,
                    lineStyle: { color: '#58a6ff', width: 1 },
                    symbol: 'none'
                });
            }
            
            const option = {
                backgroundColor: 'transparent',
                animation: false,
                tooltip: {
                    trigger: 'axis',
                    axisPointer: { type: 'cross' },
                    backgroundColor: 'rgba(28, 35, 51, 0.95)',
                    borderColor: '#30363d',
                    textStyle: { color: '#e6edf3' },
                    formatter: function(params) {
                        const data = params[0];
                        if (data && data.data && Array.isArray(data.data)) {
                            const d = data.data;
                            if (d.length >= 4 && d.every(v => typeof v === 'number' && !isNaN(v))) {
                                return `
                                    <div style="font-weight:bold">${data.axisValue}</div>
                                    <div>开盘: $${(d[0]||0).toFixed(2)}</div>
                                    <div>收盘: $${(d[1]||0).toFixed(2)}</div>
                                    <div>最低: $${(d[2]||0).toFixed(2)}</div>
                                    <div>最高: $${(d[3]||0).toFixed(2)}</div>
                                `;
                            }
                        }
                        return '';
                    }
                },
                legend: {
                    data: series.map(s => s.name),
                    textStyle: { color: '#8b949e' },
                    top: 10
                },
                grid: [
                    { left: '10%', right: '8%', height: '50%' },
                    { left: '10%', right: '8%', top: '70%', height: '20%' }
                ],
                xAxis: [
                    {
                        type: 'category',
                        data: dates,
                        axisLine: { lineStyle: { color: '#30363d' } },
                        axisLabel: { color: '#8b949e' },
                        splitLine: { show: false }
                    },
                    {
                        type: 'category',
                        gridIndex: 1,
                        data: dates,
                        axisLine: { lineStyle: { color: '#30363d' } },
                        axisLabel: { show: false },
                        splitLine: { show: false }
                    }
                ],
                yAxis: [
                    {
                        scale: true,
                        splitArea: { show: false },
                        axisLine: { lineStyle: { color: '#30363d' } },
                        axisLabel: { color: '#8b949e', formatter: '${value}' },
                        splitLine: { lineStyle: { color: 'rgba(48, 54, 61, 0.5)' } }
                    },
                    {
                        scale: true,
                        gridIndex: 1,
                        splitNumber: 2,
                        axisLabel: { show: false },
                        axisLine: { show: false },
                        axisTick: { show: false },
                        splitLine: { show: false }
                    }
                ],
                dataZoom: [
                    { type: 'inside', xAxisIndex: [0, 1], start: 60, end: 100 },
                    {
                        show: true,
                        xAxisIndex: [0, 1],
                        type: 'slider',
                        bottom: 10,
                        start: 60,
                        end: 100,
                        borderColor: '#30363d',
                        textStyle: { color: '#8b949e' }
                    }
                ],
                series: series
            };
            
            if (chartIndicators.value.includes('volume')) {
                option.series.push({
                    name: '成交量',
                    type: 'bar',
                    xAxisIndex: 1,
                    yAxisIndex: 1,
                    data: volumes,
                    itemStyle: {
                        color: function(params) {
                            const idx = params.dataIndex;
                            return ohlc[idx][1] >= ohlc[idx][0] 
                                ? 'rgba(63, 185, 80, 0.5)' 
                                : 'rgba(248, 81, 73, 0.5)';
                        }
                    }
                });
            }
            
            klineInstance.setOption(option);
        }
        
        // 初始化指标图
        function initIndicatorChart() {
            if (!indicatorChart.value || historicalData.value.length === 0) return;
            
            if (indicatorInstance) {
                indicatorInstance.dispose();
            }
            
            indicatorInstance = echarts.init(indicatorChart.value);
            
            const data = historicalData.value;
            const dates = data.map(d => d.timestamp);
            const ohlc = data.map(d => [d.open, d.close, d.low, d.high]);
            const { dif, dea, macd } = calculateMACD(ohlc);
            
            const option = {
                backgroundColor: 'transparent',
                tooltip: {
                    trigger: 'axis',
                    backgroundColor: 'rgba(28, 35, 51, 0.95)',
                    borderColor: '#30363d',
                    textStyle: { color: '#e6edf3' }
                },
                legend: {
                    data: ['DIF', 'DEA', 'MACD'],
                    textStyle: { color: '#8b949e' },
                    top: 5
                },
                grid: {
                    left: '10%',
                    right: '8%',
                    top: '20%',
                    bottom: '15%'
                },
                xAxis: {
                    type: 'category',
                    data: dates,
                    axisLine: { lineStyle: { color: '#30363d' } },
                    axisLabel: { color: '#8b949e' }
                },
                yAxis: {
                    scale: true,
                    axisLine: { lineStyle: { color: '#30363d' } },
                    axisLabel: { color: '#8b949e' },
                    splitLine: { lineStyle: { color: 'rgba(48, 54, 61, 0.5)' } }
                },
                dataZoom: [
                    { type: 'inside', start: 60, end: 100 }
                ],
                series: [
                    {
                        name: 'DIF',
                        type: 'line',
                        data: dif,
                        smooth: true,
                        lineStyle: { color: '#58a6ff', width: 1 },
                        symbol: 'none'
                    },
                    {
                        name: 'DEA',
                        type: 'line',
                        data: dea,
                        smooth: true,
                        lineStyle: { color: '#d29922', width: 1 },
                        symbol: 'none'
                    },
                    {
                        name: 'MACD',
                        type: 'bar',
                        data: macd,
                        itemStyle: {
                            color: function(params) {
                                return params.value >= 0 ? 'rgba(63, 185, 80, 0.7)' : 'rgba(248, 81, 73, 0.7)';
                            }
                        }
                    }
                ]
            };
            
            indicatorInstance.setOption(option);
        }
        
        // 初始化权益曲线图
        function initEquityChart(container, instance, equityCurve) {
            if (!container || !equityCurve || equityCurve.length === 0) return null;
            
            if (instance) {
                instance.dispose();
            }
            
            const newInstance = echarts.init(container);
            
            const dates = equityCurve.map(d => d.date);
            const equity = equityCurve.map(d => d.equity);
            
            const option = {
                backgroundColor: 'transparent',
                tooltip: {
                    trigger: 'axis',
                    backgroundColor: 'rgba(28, 35, 51, 0.95)',
                    borderColor: '#30363d',
                    textStyle: { color: '#e6edf3' },
                    formatter: function(params) {
                        const data = params[0];
                        return `${data.axisValue}<br/>权益: $${(data.value||0).toFixed(2)}`;
                    }
                },
                grid: {
                    left: '10%',
                    right: '5%',
                    top: '10%',
                    bottom: '15%'
                },
                xAxis: {
                    type: 'category',
                    data: dates,
                    axisLine: { lineStyle: { color: '#30363d' } },
                    axisLabel: { color: '#8b949e', rotate: 45 }
                },
                yAxis: {
                    type: 'value',
                    axisLine: { lineStyle: { color: '#30363d' } },
                    axisLabel: { 
                        color: '#8b949e',
                        formatter: '${value}'
                    },
                    splitLine: { lineStyle: { color: 'rgba(48, 54, 61, 0.5)' } }
                },
                series: [{
                    type: 'line',
                    data: equity,
                    smooth: true,
                    symbol: 'none',
                    lineStyle: {
                        color: '#58a6ff',
                        width: 2
                    },
                    areaStyle: {
                        color: {
                            type: 'linear',
                            x: 0, y: 0, x2: 0, y2: 1,
                            colorStops: [
                                { offset: 0, color: 'rgba(88, 166, 255, 0.3)' },
                                { offset: 1, color: 'rgba(88, 166, 255, 0)' }
                            ]
                        }
                    }
                }]
            };
            
            newInstance.setOption(option);
            return newInstance;
        }
        
        // 初始化投资组合图
        function initPortfolioChart() {
            if (!portfolioChart.value) return;
            
            if (portfolioInstance) {
                portfolioInstance.dispose();
            }
            
            portfolioInstance = echarts.init(portfolioChart.value);
            
            const pieData = [
                { value: portfolio.cash, name: 'USDT' },
                ...holdings.value.map(h => ({
                    value: h.market_value,
                    name: h.symbol
                }))
            ];
            
            const option = {
                backgroundColor: 'transparent',
                tooltip: {
                    trigger: 'item',
                    backgroundColor: 'rgba(28, 35, 51, 0.95)',
                    borderColor: '#30363d',
                    textStyle: { color: '#e6edf3' },
                    formatter: '{b}: ${c} ({d}%)'
                },
                legend: {
                    orient: 'vertical',
                    right: '5%',
                    top: 'center',
                    textStyle: { color: '#8b949e' }
                },
                series: [{
                    type: 'pie',
                    radius: ['40%', '70%'],
                    center: ['40%', '50%'],
                    avoidLabelOverlap: false,
                    itemStyle: {
                        borderRadius: 10,
                        borderColor: '#1c2333',
                        borderWidth: 2
                    },
                    label: { show: false },
                    emphasis: {
                        label: { show: true, fontSize: 14, fontWeight: 'bold' }
                    },
                    labelLine: { show: false },
                    data: pieData
                }]
            };
            
            portfolioInstance.setOption(option);
        }
        
        // 添加日志
        function addLog(level, message) {
            const now = new Date();
            const time = now.toLocaleTimeString('zh-CN');
            logs.value.unshift({ time, level, message });
            
            if (logs.value.length > 500) {
                logs.value.pop();
            }
        }
        
        // 格式化成交量
        function formatVolume(vol) {
            if (!vol) return '0';
            if (vol >= 100000000) {
                return (vol / 100000000).toFixed(1) + '亿';
            } else if (vol >= 10000) {
                return (vol / 10000).toFixed(1) + '万';
            }
            return vol.toString();
        }
        
        // 格式化成交额
        function formatMarketCap(cap) {
            if (!cap) return '-';
            if (cap >= 1000000000000) {
                return (cap / 1000000000000).toFixed(2) + '万亿';
            } else if (cap >= 100000000) {
                return (cap / 100000000).toFixed(2) + '亿';
            } else if (cap >= 10000) {
                return (cap / 10000).toFixed(2) + '万';
            }
            return cap.toString();
        }
        
        // 扫描结果行样式
        function scanRowClass({ row }) {
            if (row.signal === 'buy') return 'success-row';
            if (row.signal === 'sell') return 'danger-row';
            return '';
        }

        // 延迟颜色分级（避免在Vue模板属性值中用<符号导致编译报错）
        function latencyClass(type) {
            const v = monitor.latency[type];
            if (type === 'ws') return v < 100 ? 'good' : v < 500 ? 'warn' : 'bad';
            if (type === 'rest') return v < 200 ? 'good' : v < 1000 ? 'warn' : 'bad';
            return 'good';
        }
        function getCurrentPrice(symbol) {
            // 直接查
            let ticker = realtimePrices.value[symbol];
            if (ticker) return ticker.price || 0;
            // 剥掉-SWAP后缀查base
            const base = symbol.replace('-SWAP', '').replace('-USDT', '');
            const candidates = [
                base + '-USDT-SWAP',
                base + '-USDT',
                base
            ];
            for (const c of candidates) {
                ticker = realtimePrices.value[c];
                if (ticker && ticker.price) return ticker.price;
            }
            return 0;
        }
        
        // 获取涨跌幅（监控面板用）- 自动适配后缀
        function getPriceChange(symbol) {
            let ticker = realtimePrices.value[symbol];
            if (ticker && ticker.change_pct !== undefined) return ticker.change_pct || 0;
            const base = symbol.replace('-SWAP', '').replace('-USDT', '');
            const candidates = [
                base + '-USDT-SWAP',
                base + '-USDT',
                base
            ];
            for (const c of candidates) {
                ticker = realtimePrices.value[c];
                if (ticker && ticker.change_pct !== undefined) return ticker.change_pct || 0;
            }
            return 0;
        }
        
        // 计算持仓收益率
        function getPnlPct(symbol, entryPrice) {
            const currentPrice = getCurrentPrice(symbol);
            if (!currentPrice || !entryPrice) return 0;
            return (currentPrice - entryPrice) / entryPrice * 100;
        }
        
        // 加载交易对列表
        // 检查是否需要弹窗填写API Key
        async function checkSetup() {
            try {
                // 检查API Key是否已配置
                const res = await fetch(API_BASE + '/api/setup/status');
                const data = await res.json();
                
                if (!data.needs_setup) {
                    // 已配置，更新访问时间，不弹窗
                    localStorage.setItem('last_visit_time', Date.now().toString());
                    return;
                }
                
                // 未配置，检查最后访问时间
                const lastVisit = localStorage.getItem('last_visit_time');
                if (lastVisit) {
                    const daysSince = (Date.now() - parseInt(lastVisit)) / (1000 * 60 * 60 * 24);
                    if (daysSince < 7) {
                        // 7天内有访问过，不弹窗
                        console.log('7天内有访问记录(' + Math.floor(daysSince) + '天前)，跳过弹窗');
                        return;
                    }
                }
                
                // 首次访问或超过7天未访问且未配置Key，弹窗
                showSetup.value = true;
                console.log('需要填写API Key');
            } catch (e) {
                console.error('checkSetup failed:', e);
            }
        }
        
        // 提交API Key设置
        async function submitSetup() {
            setupError.value = '';
            if (!setupForm.value.realApiKey || !setupForm.value.realSecretKey || !setupForm.value.realPassphrase) {
                setupError.value = '实盘API Key、Secret Key、Passphrase必填';
                return;
            }
            setupLoading.value = true;
            try {
                const res = await fetch(API_BASE + '/api/setup/keys', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        real_api_key: setupForm.value.realApiKey,
                        real_secret_key: setupForm.value.realSecretKey,
                        real_passphrase: setupForm.value.realPassphrase,
                        demo_api_key: setupForm.value.demoApiKey,
                        demo_secret_key: setupForm.value.demoSecretKey,
                        demo_passphrase: setupForm.value.demoPassphrase
                    })
                });
                const data = await res.json();
                if (data.error) {
                    setupError.value = data.error;
                } else {
                    showSetup.value = false;
                    localStorage.setItem('api_key_setup_time', Date.now().toString());
                    location.reload();
                }
            } catch (e) {
                setupError.value = '保存失败: ' + e.message;
            } finally {
                setupLoading.value = false;
            }
        }
        
        async function loadSymbols() {
            try {
                const response = await fetch(`${API_BASE}/api/symbols`);
                const data = await response.json();
                if (data.symbols) {
                    symbols.value = data.symbols;
                }
            } catch (error) {
                console.error('加载交易对列表失败:', error);
            }
        }
        
        // 按市场类型加载交易对
        async function loadSymbolsByType(type) {
            try {
                const endpoint = type === 'contract' ? '/api/symbols/contract' : '/api/symbols/spot';
                const response = await fetch(`${API_BASE}${endpoint}`);
                const data = await response.json();
                if (data.symbols) {
                    symbols.value = data.symbols;
                    addLog('info', `加载${type === 'contract' ? '合约' : '现货'}交易对: ${data.symbols.length}个`);
                }
            } catch (error) {
                console.error('加载交易对列表失败:', error);
                addLog('error', '加载交易对列表失败');
            }
        }
        
        // 切换市场类型
        async function onMarketTypeChange(type) {
            marketType.value = type;
            localStorage.setItem('marketType', type);
            await loadSymbolsByType(type);
            // 选择第一个交易对
            if (symbols.value.length > 0) {
                selectedSymbol.value = symbols.value[0];
                await loadData();
            }
        }

        // 自动交易模式切换（现货/合约）
        async function onAutoTradeTypeChange(type) {
            marketType.value = type;
            localStorage.setItem('marketType', type);
            if (type === 'contract') {
                // 加载SWAP合约币种列表
                try {
                    const res = await fetch(`${API_BASE}/api/symbols/contract`);
                    const data = await res.json();
                    if (data.symbols && data.symbols.length > 0) {
                        symbols.value = data.symbols;
                        // 默认选前5个
                        autoTrade.symbols = data.symbols;  // 用全部币种，不要slice(0,5)
                        localStorage.setItem('autoTradeSymbols', JSON.stringify(autoTrade.symbols));
                        addLog('info', `加载合约交易对: ${data.symbols.length}个`);
                    }
                } catch (e) {
                    console.error('加载合约交易对失败:', e);
                }
            } else {
                // 切回现货，重新加载现货币种
                await loadSymbols();
                autoTrade.symbols = ['BTC-USDT', 'ETH-USDT', 'SOL-USDT', 'DOGE-USDT', 'XRP-USDT'];
                localStorage.setItem('autoTradeSymbols', JSON.stringify(autoTrade.symbols));
            }
            // 同步WebSocket订阅
            onAutoTradeSymbolsChange(autoTrade.symbols);
        }
        
        // 加载历史数据
        async function loadHistoricalData() {
            loading.value = true;
            klineLocked = true; // 锁定K线图，防止WebSocket干扰
            addLog('info', `正在加载 ${selectedSymbol.value} 历史数据 (${chartInterval.value})...`);
            
            try {
                const url = `${API_BASE}/api/data/historical/${selectedSymbol.value}?interval=${chartInterval.value}`;
                console.log('Fetching historical data from:', url);
                
                const response = await fetch(url);
                const data = await response.json();
                
                console.log('Historical data response:', data);
                
                if (data.error) {
                    throw new Error(data.error);
                }
                
                historicalData.value = data.data;
                console.log('historicalData set, length:', data.data.length);
                
                addLog('success', `${selectedSymbol.value} 历史数据加载完成 (${data.count}条, 周期: ${chartInterval.value})`);
                
                // 更新图表
                console.log('Calling nextTick to init charts');
                nextTick(() => {
                    console.log('In nextTick, calling initKlineChart');
                    initKlineChart();
                    initIndicatorChart();
                    klineLocked = false; // 解锁
                });
            } catch (error) {
                console.error('loadHistoricalData error:', error);
                addLog('error', `加载历史数据失败: ${error.message}`);
                ElMessage.error(`加载数据失败: ${error.message}`);
                klineLocked = false;
            } finally {
                loading.value = false;
            }
        }
        
        // 加载实时数据
        async function loadRealtimeData() {
            try {
                const response = await fetch(`${API_BASE}/api/data/realtime/${selectedSymbol.value}`);
                const data = await response.json();
                
                if (data.error) {
                    throw new Error(data.error);
                }
                
                // 更新实时价格缓存（computed属性会自动派生）
                const rpd = { ...realtimePrices.value };
                rpd[selectedSymbol.value] = {
                    symbol: selectedSymbol.value,
                    price: data.close,
                    open_24h: data.open,
                    high_24h: data.high,
                    low_24h: data.low,
                    volume_24h: data.volume,
                    turnover_24h: data.turnover,
                    change_pct: data.open > 0 ? ((data.close - data.open) / data.open * 100) : 0,
                    timestamp: Date.now()
                };
                realtimePrices.value = rpd;
                
                addLog('info', `${selectedSymbol.value} 实时价格: $${(data.close||0).toFixed(2)}`);
            } catch (error) {
                addLog('error', `获取实时数据失败: ${error.message}`);
            }
        }
        
        // 加载数据
        async function loadData() {
            await Promise.all([
                loadHistoricalData(),
                loadRealtimeData(),
                loadPortfolio()
            ]);
        }
        
        // 切换K线周期时只加载历史数据
        async function onIntervalChange() {
            addLog('info', `切换K线周期: ${chartInterval.value}`);
            await loadHistoricalData();
        }

        // 加载交易记录（SQLite持久化）
        async function loadTradeHistory() {
            try {
                const [tradesRes, statsRes] = await Promise.all([
                    fetch(`${API_BASE}/api/trades?limit=100`),
                    fetch(`${API_BASE}/api/trades/stats`)
                ]);
                const tradesData = await tradesRes.json();
                const statsData = await statsRes.json();
                tradeHistoryRecords.value = tradesData.trades || [];
                tradeStats.value = statsData || {};
            } catch (e) {
                console.error('加载交易记录失败:', e);
            }
        }

        async function loadTradeAnalysis() {
            try {
                const res = await fetch(`${API_BASE}/api/trades/analysis`);
                const data = await res.json();
                if (data.error) { console.error(data.error); return; }
                tradeAnalysis.value = data;
                // 渲染收益曲线
                nextTick(() => {
                    if (data.equity_curve && data.equity_curve.length > 0 && equityChartRef.value && typeof echarts !== 'undefined') {
                        const chart = echarts.init(equityChartRef.value);
                        chart.setOption({
                            grid: { top: 10, right: 20, bottom: 30, left: 50 },
                            xAxis: { type: 'category', data: data.equity_curve.map(p => p.time), axisLabel: { fontSize: 10, color: '#999' } },
                            yAxis: { type: 'value', axisLabel: { fontSize: 10, color: '#999', formatter: '${value}' } },
                            series: [{
                                type: 'line', data: data.equity_curve.map(p => p.cum_pnl),
                                smooth: true, lineStyle: { width: 2, color: '#22c55e' },
                                areaStyle: { color: { type: 'linear', x: 0, y: 0, x2: 0, y2: 1, colorStops: [{ offset: 0, color: 'rgba(34,197,94,0.3)' }, { offset: 1, color: 'rgba(34,197,94,0)' }] } },
                                itemStyle: { color: '#22c55e' }
                            }],
                            tooltip: { trigger: 'axis', formatter: params => `${params[0].axisValue}<br/>累计: $${params[0].value.toFixed(4)}` }
                        });
                        window.addEventListener('resize', () => chart.resize());
                    }
                });
            } catch (e) {
                console.error('加载交易分析失败:', e);
            }
        }

        // 自动加载K线图数据（带重试+echarts检查）
        async function autoLoadKline() {
            try {
                // 等待echarts加载完成
                for (let i = 0; i < 20; i++) {
                    if (typeof echarts !== 'undefined') break;
                    await new Promise(r => setTimeout(r, 200));
                }
                if (typeof echarts === 'undefined') {
                    console.error('echarts未加载');
                    return;
                }
                const url = `${API_BASE}/api/data/historical/${selectedSymbol.value}?interval=${chartInterval.value}`;
                const response = await fetch(url);
                const data = await response.json();
                if (data.error) throw new Error(data.error);
                historicalData.value = data.data || [];
                if (historicalData.value.length > 0) {
                    // 多次重试确保容器就绪
                    for (let attempt = 0; attempt < 10; attempt++) {
                        await nextTick();
                        await new Promise(r => setTimeout(r, 300));
                        if (klineChart.value && klineChart.value.offsetWidth > 0) {
                            initKlineChart();
                            console.log('K线图初始化成功 (attempt ' + (attempt + 1) + ')');
                            return;
                        }
                    }
                    console.error('K线图容器始终未就绪');
                }
            } catch (error) {
                console.error('自动加载K线失败:', error);
            }
        }

        // 加载投资组合（欧易账户信息 - 合并交易+资金账户）
        async function loadPortfolio(silent = false) {
            try {
                const response = await fetch(`${API_BASE}/api/portfolio`);
                const data = await response.json();
                
                // 更新总资产（合并交易+资金账户）
                portfolio.total_equity = data.total_equity || 0;
                portfolio.trading_equity = data.trading_equity || 0;
                portfolio.funding_equity = data.funding_equity || 0;
                portfolio.cash = data.cash || 0;
                portfolio.market_value = data.market_value || 0;
                portfolio.total_return = data.total_return || 0;
                
                // 更新持仓（合约持仓）
                if (data.positions) {
                    portfolio.positions = data.positions;
                }
                
                // 更新资产列表（交易账户+资金账户合并）
                if (data.holdings && data.holdings.length > 0) {
                    holdings.value = data.holdings.map(h => ({
                        symbol: h.symbol,
                        quantity: h.quantity,
                        avg_cost: h.avg_cost || 0,
                        current_price: h.current_price || 0,
                        market_value: h.market_value || 0,
                        unrealized_pnl: h.unrealized_pnl || 0,
                        unrealized_pnl_pct: h.unrealized_pnl_pct || 0,
                        account: h.account || 'trading'  // 区分交易/资金账户
                    }));
                } else {
                    holdings.value = [];
                }
                
                if (!silent) {
                    addLog('info', `欧易账户同步: 总资产 $${(portfolio.total_equity||0).toFixed(3)} (交易 $${(portfolio.trading_equity||0).toFixed(3)} + 资金 $${(portfolio.funding_equity||0).toFixed(3)})`);
                }
            } catch (error) {
                console.error('加载投资组合失败:', error);
                if (!silent) {
                    addLog('warning', '欧易账户信息加载失败，请检查API配置');
                }
            }
        }
        
        // 加载账户信息
        async function loadAccountInfo(silent = false) {
            try {
                // 加载完整余额
                const balanceRes = await fetch(`${API_BASE}/api/account/balance/full`);
                const balanceData = await balanceRes.json();
                
                accountInfo.totalEq = balanceData.totalEq || 0;
                accountDetails.value = balanceData.details || [];
                
                // 计算可用和冻结
                let avail = 0, frozen = 0;
                accountDetails.value.forEach(d => {
                    avail += d.availBal || 0;
                    frozen += d.frozenBal || 0;
                });
                accountInfo.availEq = avail;
                accountInfo.frozenEq = frozen;
                
                // 加载持仓
                const posRes = await fetch(`${API_BASE}/api/account/positions`);
                const posData = await posRes.json();
                accountPositions.value = posData.positions || [];
                accountInfo.positionCount = accountPositions.value.length;
                
                // 引擎没运行时，从OKX直接加载数据
                if (!autoTrade.running) {
                    autoTrade.balance = balanceData.totalEq || 0;
                    autoTrade.totalEquity = balanceData.totalEq || 0;
                }
                // 始终加载OKX持仓（不管引擎是否运行）
                const cp = {};
                let totalUpl = 0;
                let swapCount = 0;
                if (accountPositions.value.length > 0) {
                    for (const p of accountPositions.value) {
                        if (!p.instId || !p.instId.endsWith('-SWAP')) continue;
                        const posSize = parseFloat(p.pos || 0);
                        if (posSize === 0) continue;
                        const baseSym = p.instId.replace('-SWAP', '');
                        const avgPx = parseFloat(p.avgPx || 0);
                        const lastPx = parseFloat(p.markPx || p.last || avgPx);
                        const upl = parseFloat(p.upl || 0);
                        const lever = parseInt(p.lever || 10);
                        const margin = parseFloat(p.margin || 0);
                        // 统一价格源：只用WS实时价，不用OKX markPx（避免跳闪）
                        const wsPrice = realtimePrices.value[baseSym + '-USDT-SWAP'] || realtimePrices.value[baseSym + '-USDT'];
                        const currentPrice = wsPrice ? wsPrice.price : lastPx;
                        const pnl_pct = avgPx > 0 ? ((currentPrice - avgPx) / avgPx * 100) : 0;
                        cp[baseSym] = {
                            symbol: p.instId,
                            side: posSize > 0 ? 'long' : 'short',
                            entry_price: avgPx,
                            current_price: currentPrice,
                            size: Math.abs(posSize),
                            leverage: lever,
                            margin_mode: p.mgnMode || 'cross',
                            ct_val: 0,
                            pnl_pct: posSize > 0 ? pnl_pct : -pnl_pct,
                            upl: upl,
                            margin: margin,
                            stop_loss: 0,
                            take_profit: 0,
                            entry_time: '',
                            cost_known: false
                        };
                        totalUpl += upl;
                        swapCount++;
                    }
                }
                // 只在引擎未运行时更新持仓（引擎运行时由statusPoll更新，避免重复渲染导致跳闪）
                if (!autoTrade.running) {
                    if (Object.keys(cp).length > 0) {
                        autoTrade.contractPositions = cp;
                        autoTrade.contractPnl = Math.round(totalUpl * 100) / 100;
                        autoTrade.contractTrades = swapCount;
                        // 持仓变化后重新订阅WebSocket
                        _subscribeAllSymbols();
                    } else {
                        // 引擎未运行时，OKX无合约持仓则清空
                        autoTrade.contractPositions = {};
                        autoTrade.contractPnl = 0;
                        autoTrade.contractTrades = 0;
                    }
                }
                
                // 加载未成交订单
                const orderRes = await fetch(`${API_BASE}/api/account/orders`);
                const orderData = await orderRes.json();
                pendingOrders.value = orderData.orders || [];
                
                if (!silent) {
                    addLog('success', '账户信息加载完成');
                }
            } catch (error) {
                console.error('加载账户信息失败:', error);
                if (!silent) {
                    addLog('error', '加载账户信息失败: ' + error.message);
                }
            }
        }
        
        // 资金划转
        async function doTransfer() {
            if (!transferForm.value.amount || parseFloat(transferForm.value.amount) <= 0) {
                ElMessage.warning('请输入划转金额');
                return;
            }
            transferLoading.value = true;
            try {
                const response = await fetch(`${API_BASE}/api/account/transfer`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        amount: transferForm.value.amount,
                        currency: 'USDT',
                        direction: transferForm.value.direction
                    })
                });
                const data = await response.json();
                if (data.success) {
                    ElMessage.success(data.message || '划转成功');
                    transferForm.value.amount = '';
                    await loadPortfolio(false);
                    await loadAccountInfo(false);
                } else {
                    ElMessage.error(data.message || '划转失败');
                }
            } catch (error) {
                ElMessage.error('划转失败: ' + error.message);
            } finally {
                transferLoading.value = false;
            }
        }
        
        // 全部划转
        function transferAll() {
            if (transferForm.value.direction === 'funding_to_trading') {
                transferForm.value.amount = (portfolio.funding_equity||0).toFixed(3);
            } else {
                transferForm.value.amount = (portfolio.trading_equity||0).toFixed(3);
            }
        }
        
        // 一键卖出小币种
        async function sellAllCoins() {
            try {
                await ElMessageBox.confirm(
                    '将卖出所有非USDT资产换成USDT，确认继续？',
                    '一键卖出确认',
                    { confirmButtonText: '确认卖出', cancelButtonText: '取消', type: 'warning' }
                );
            } catch {
                return;
            }
            sellAllLoading.value = true;
            try {
                const response = await fetch(`${API_BASE}/api/account/sell-all`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' }
                });
                const data = await response.json();
                if (data.success) {
                    const results = data.results || [];
                    const sold = results.filter(r => r.status === 'ok').length;
                    const skipped = results.filter(r => r.status === 'skip').length;
                    const failed = results.filter(r => r.status === 'error').length;
                    let msg = `卖出完成: ${sold}个成功`;
                    if (skipped > 0) msg += `, ${skipped}个跳过`;
                    if (failed > 0) msg += `, ${failed}个失败`;
                    ElMessage.success(msg);
                    await loadPortfolio(false);
                    await loadAccountInfo(false);
                } else {
                    ElMessage.error(data.message || '操作失败');
                }
            } catch (error) {
                ElMessage.error('操作失败: ' + error.message);
            } finally {
                sellAllLoading.value = false;
            }
        }
        
        // 取消订单
        async function cancelOrder(order) {
            try {
                const response = await fetch(`${API_BASE}/api/trade/cancel`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        symbol: order.instId,
                        order_id: order.ordId
                    })
                });
                const data = await response.json();
                if (data.success) {
                    ElMessage.success('订单已取消');
                    loadAccountInfo();
                } else {
                    ElMessage.error(data.message || '取消失败');
                }
            } catch (error) {
                ElMessage.error('取消订单失败: ' + error.message);
            }
        }
        
        // 加载自动交易引擎状态
        async function loadAutoTradeStatus() {
            try {
                const res = await fetch(`${API_BASE}/api/autotrade/status`);
                const data = await res.json();
                autoTrade.running = data.running || false;
                autoTrade.pnl = data.pnl || 0;
                // 同步模式（后端返回 'demo' 或 'real'/'live'）
                if (data.mode) {
                    autoTrade.mode = data.mode === 'live' ? 'live' : data.mode;
                }
                autoTrade.trades = data.trades || 0;
                autoTrade.winRate = data.winRate || 0;
                autoTrade.recentTrades = data.recentTrades || [];
                autoTrade.positions = data.positions || {};
                if (data.running) {
                    autoTrade.balance = data.balance || 0;
                    autoTrade.totalEquity = data.totalEquity || 0;
                    autoTrade.contractPositions = data.contractPositions || {};
                    autoTrade.contractPnl = data.contractPnl || 0;
                    autoTrade.contractTrades = data.contractTrades || 0;
                }
                autoTrade.contractWinRate = data.contractWinRate || 0;
                autoTrade.monitoredSymbols = data.monitoredSymbols || 0;
                autoTrade.activeSignals = data.activeSignals || 0;
                autoTrade.lastScanTime = data.lastScanTime || '未扫描';
                autoTrade.regime = data.regime || { dominant: 'unknown', detail: {}, total: 0 };
                autoTrade.tradeLog = data.tradeLog || [];
            } catch (e) {
                console.error('loadAutoTradeStatus failed:', e);
            }
        }
        
        // 合约平仓
        async function closeContractPosition(symbol) {
            try {
                await ElMessageBox.confirm(
                    `确定要平仓 ${symbol} 吗？`,
                    '确认平仓',
                    { confirmButtonText: '确定平仓', cancelButtonText: '取消', type: 'warning' }
                );
            } catch {
                return; // 用户取消
            }
            
            try {
                const response = await fetch(`${API_BASE}/api/trade/contract/close`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        symbol: symbol,
                        mgn_mode: autoTrade.marginMode || 'cross',
                        lever: autoTrade.leverage || '10'
                    })
                });
                const data = await response.json();
                if (data.success) {
                    ElMessage.success(data.message || '平仓成功');
                    // 刷新持仓和余额
                    setTimeout(() => loadAutoTradeStatus(), 1000);
                    loadAccountInfo();
                } else {
                    ElMessage.error(data.message || '平仓失败');
                }
            } catch (error) {
                ElMessage.error('平仓请求失败: ' + error.message);
            }
        }

        // 切换模拟盘/实盘模式
        async function onModeChange(newMode) {
            // 如果引擎没在运行，只更新本地状态，下次启动生效
            if (!autoTrade.running) {
                autoTrade.mode = newMode;
                return;
            }

            // 引擎运行中，需要调用API切换
            const oldMode = autoTrade.mode;  // 记住旧值用于取消时恢复
            const isDemo = newMode === 'demo';
            const modeLabel = isDemo ? '🟡 模拟盘' : '🔴 实盘';
            const confirmMsg = isDemo
                ? '切换到模拟盘模式：引擎将自动重启，使用模拟资金交易。确认切换？'
                : '⚠️ 切换到实盘模式：引擎将自动重启，使用真实资金交易！确认切换？';

            try {
                await ElMessageBox.confirm(
                    confirmMsg,
                    `${modeLabel} 切换确认`,
                    {
                        confirmButtonText: '确认切换',
                        cancelButtonText: '取消',
                        type: isDemo ? 'info' : 'warning'
                    }
                );
            } catch {
                // 用户取消，恢复原来的模式
                autoTrade.mode = oldMode;
                return;
            }

            try {
                const res = await fetch(`${API_BASE}/api/autotrade/switch-mode`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ mode: newMode })
                });
                const data = await res.json();
                if (data.success) {
                    autoTrade.mode = newMode;
                    ElMessage.success(data.message || `${modeLabel} 切换成功`);
                    addLog('success', data.message || `已切换到${modeLabel}`);
                    // 刷新状态
                    setTimeout(() => loadAutoTradeStatus(), 1000);
                } else {
                    ElMessage.error(data.message || '切换失败');
                    autoTrade.mode = oldMode;
                }
            } catch (error) {
                ElMessage.error('切换失败: ' + error.message);
                autoTrade.mode = oldMode;
            }
        }

        // 切换自动交易
        async function toggleAutoTrade() {
            // 先同步引擎状态
            try {
                const statusRes = await fetch(`${API_BASE}/api/autotrade/status`);
                const statusData = await statusRes.json();
                autoTrade.running = statusData.running || false;
            } catch (e) {}
            
            if (autoTrade.running) {
                // 停止
                try {
                    const res = await fetch(`${API_BASE}/api/autotrade/stop`, { method: 'POST' });
                    const data = await res.json();
                    autoTrade.running = false;
                    addLog('info', data.message || '自动交易已停止');
                    ElMessage.info('自动交易已停止');
                } catch (error) {
                    ElMessage.error('停止失败');
                }
            } else {
                // 启动 - 根据模式显示不同确认信息
                const isDemo = autoTrade.mode === 'demo';
                const isPaper = autoTrade.mode === 'paper';
                const isSafe = isDemo || isPaper;
                const confirmTitle = isSafe ? '模拟盘交易确认' : '⚠️ 实盘交易确认';
                const confirmMsg = isDemo
                    ? '🟡 您即将启动OKX模拟盘自动交易，系统将使用模拟资金在OKX真实环境中执行订单。确认继续？'
                    : isPaper
                    ? '您即将启动本地模拟交易，不连接OKX。确认继续？'
                    : '⚠️ 您即将启动实盘自动交易，系统将使用真实资金进行交易！确认继续？';
                try {
                    await ElMessageBox.confirm(
                        confirmMsg,
                        confirmTitle,
                        { confirmButtonText: '确认启动', cancelButtonText: '取消', type: isSafe ? 'info' : 'warning' }
                    );
                } catch {
                    return;
                }
                
                try {
                    const response = await fetch(`${API_BASE}/api/autotrade/start`, {
                        method: 'POST',
                        headers: { 'Content-Type': 'application/json' },
                        body: JSON.stringify({
                            mode: autoTrade.mode,
                            realtime: autoTrade.realtime,
                            symbols: autoTrade.symbols,
                            scanAll: autoTrade.scanAll, // [2026-09-03] 全选=true扫全部, 否则默认PF前200
                            tradeType: autoTrade.tradeType,
                            leverage: autoTrade.leverage,
                            marginMode: autoTrade.marginMode,
                            maxPositions: autoTrade.maxPositions,
                            riskPerTrade: autoTrade.riskPerTrade,
                            scanInterval: autoTrade.scanInterval,
                            autoScan: true
                        })
                    });
                    const data = await response.json();
                    if (data.success) {
                        autoTrade.running = true;
                        addLog('success', data.message || '自动交易已启动');
                        ElMessage.success('自动交易已启动');
                    } else {
                        ElMessage.error(data.message || '启动失败');
                    }
                } catch (error) {
                    ElMessage.error('启动失败: ' + error.message);
                }
            }
        }
        
        // 重启服务器
        async function restartServer() {
            try {
                await ElMessageBox.confirm(
                    '确定要重启服务器吗？重启期间交易会短暂中断（约3-5秒）。',
                    '重启确认',
                    { confirmButtonText: '确认重启', cancelButtonText: '取消', type: 'warning' }
                );
            } catch {
                return;
            }
            autoTrade.restarting = true;
            try {
                const res = await fetch(`${API_BASE}/api/server/restart`, { method: 'POST' });
                const data = await res.json();
                if (data.success) {
                    ElMessage.success('服务器正在重启，请等待几秒后刷新页面');
                    // 3秒后开始轮询检测服务器是否恢复
                    setTimeout(() => {
                        const poll = setInterval(async () => {
                            try {
                                const r = await fetch(`${API_BASE}/api/autotrade/status`);
                                if (r.ok) {
                                    clearInterval(poll);
                                    autoTrade.restarting = false;
                                    ElMessage.success('服务器已恢复！');
                                }
                            } catch {}
                        }, 2000);
                    }, 3000);
                } else {
                    autoTrade.restarting = false;
                    ElMessage.error(data.message || '重启失败');
                }
            } catch {
                // 服务器已经关闭了，开始轮询等它回来
                setTimeout(() => {
                    const poll = setInterval(async () => {
                        try {
                            const r = await fetch(`${API_BASE}/api/autotrade/status`);
                            if (r.ok) {
                                clearInterval(poll);
                                autoTrade.restarting = false;
                                ElMessage.success('服务器已恢复！');
                            }
                        } catch {}
                    }, 2000);
                }, 3000);
            }
        }
        
        // 切换页面
        let _tabLoadingTimer = null;
        function handleTabChange(tab) {
            activeTab.value = tab;
            addLog('info', `切换到 ${tab} 页面`);

            // 显示加载状态（除logs页外）
            if (tab !== 'logs') {
                pageLoading.value = true;
                clearTimeout(_tabLoadingTimer);
                _tabLoadingTimer = setTimeout(() => { pageLoading.value = false; }, 8000); // 安全超时
            }

            nextTick(() => {
                if (tab === 'dashboard') {
                    if (!klineLocked && historicalData.value.length > 0) {
                        initKlineChart();
                        initIndicatorChart();
                    } else if (historicalData.value.length === 0) {
                        loadData().then(() => { pageLoading.value = false; });
                    } else {
                        pageLoading.value = false;
                    }
                } else if (tab === 'portfolio') {
                    loadPortfolio().then(() => initPortfolioChart()).finally(() => { pageLoading.value = false; });
                } else if (tab === 'account') {
                    loadAccountInfo().finally(() => { pageLoading.value = false; });
                } else if (tab === 'tradehistory') {
                    loadTradeHistory().then(() => loadTradeAnalysis()).finally(() => { pageLoading.value = false; });
                } else if (tab === 'backtest') {
                    pageLoading.value = false;
                } else if (tab === 'trading') {
                    pageLoading.value = false;
                } else if (tab === 'autotrade') {
                    pageLoading.value = false;
                } else {
                    pageLoading.value = false;
                }
            });
        }
        
        // 选择交易对
        function onSymbolChange(symbol) {
            addLog('info', `切换到 ${symbol}`);
            subscribeSymbol(symbol);
            _lastSubscribedKey = ''; // 重置，强制重新订阅
            _subscribeAllSymbols();
            klineLocked = true; // 锁定K线图
            loadData();
        }
        
        // 选择策略
        function selectStrategy(name) {
            selectedStrategy.value = name;
            addLog('info', `选择策略: ${name}`);
        }

        // 自动交易币种变更 - 选了就订阅实时数据
        async function onAutoTradeSymbolsChange(symbols) {
            // 不重新订阅（只订阅有持仓的币种，不是所有选中的币种）
            try {
                const res = await fetch(`${API_BASE}/api/autotrade/update-symbols`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ symbols })
                });
                const data = await res.json();
                if (data.success) {
                    addLog('info', `实时订阅已更新: ${symbols.length}个币种`);
                }
            } catch (e) {
                console.error('更新订阅失败:', e);
            }
        }

        // 全选币种 = OKX全部可交易SWAP合约(实盘~453), 不受pf14白名单限制
        async function selectAllSymbols() {
            let all = [...symbols.value];
            try {
                const res = await fetch(`${API_BASE}/api/symbols/all`);
                const data = await res.json();
                if (data.symbols && data.symbols.length > 0) {
                    all = autoTrade.tradeType === 'contract'
                        ? data.symbols
                        : data.symbols.map(s => s.replace('-USDT-SWAP', '-USDT'));
                }
            } catch (e) {
                console.warn('全选拉全量币失败, 回退symbols.value', e);
            }
            autoTrade.symbols = all;
            autoTrade.scanAll = true;  // [2026-09-03] 全选=扫描全部可交易币(后端不过pf14白名单)
            autoTrade.selectedCategories = [];  // [2026-09-06] 全选=全量扫描, 清除分类选中态
            localStorage.setItem('autoTradeSymbols', JSON.stringify(autoTrade.symbols));
            onAutoTradeSymbolsChange(autoTrade.symbols);
        }

        // 清空币种
        function clearAllSymbols() {
            autoTrade.symbols = [];
            autoTrade.scanAll = false;
            localStorage.setItem('autoTradeSymbols', '[]');
        }

        // 获取各分类的币种列表
        function getHotSymbols() {
            const baseSymbols = [
                'BTC-USDT', 'ETH-USDT', 'SOL-USDT', 'XRP-USDT', 'DOGE-USDT',
                'PEPE-USDT', 'SUI-USDT', 'ARB-USDT', 'WIF-USDT', 'AVAX-USDT',
                'LINK-USDT', 'ADA-USDT', 'DOT-USDT', 'MATIC-USDT', 'UNI-USDT'
            ];
            return autoTrade.tradeType === 'contract'
                ? baseSymbols.map(s => s + '-SWAP')
                : baseSymbols;
        }

        function getMemeSymbols() {
            const altcoinKeywords = [
                'DOGE', 'SHIB', 'PEPE', 'FLOKI', 'BONK', 'WIF', 'TURBO',
                'PEOPLE', 'BABYDOGE', 'NEIRO', 'BRETT', 'POPCAT', 'BOME',
                'MEW', 'MEME', 'MYRO', 'SLERF', 'MOG', 'GIGA', 'TOSHI',
                'SPX', 'WEN', 'CAT', 'DOG', 'RATS',
                'UNI', 'AAVE', 'MKR', 'COMP', 'SNX', 'CRV', 'DYDX',
                'SUSHI', '1INCH', 'LDO', 'RPL', 'PENDLE', 'JUP',
                'ARB', 'OP', 'STRK', 'MATIC', 'IMX', 'METIS', 'MANTA',
                'FET', 'RNDR', 'TAO', 'AKT', 'WLD', 'ARKM', 'AI',
                'PHB', 'NFP', 'AI16Z', 'VIRTUAL', 'AIOT',
                'SUI', 'APT', 'SEI', 'NEAR', 'TON', 'INJ', 'TIA',
                'KAVA', 'KAS', 'ALT', 'ZETA', 'BERA',
                'OKB', 'GT', 'BGB', 'MX',
                'ORDI', 'SATS', '1000SATS', 'RIF', 'STX',
                'FIL', 'AR', 'RNDR', 'THETA', 'HNT', 'IOTX',
                'AXS', 'MANA', 'SAND', 'GALA', 'IMX', 'BEAM',
                'ONDO', 'POLYX', 'CFG', 'TRU',
                'LINK', 'DOT', 'ATOM', 'FTM', 'ALGO', 'EGLD',
                'RUNE', 'RAY', 'ORCA', 'PYTH', 'JTO', 'W'
            ];
            const sourceList = autoTrade.tradeType === 'contract'
                ? symbols.value.map(s => s.endsWith('-SWAP') ? s : s + '-SWAP')
                : symbols.value;
            const matched = sourceList.filter(s => {
                const name = s.replace('-USDT-SWAP', '').replace('-USDT', '').toUpperCase();
                return altcoinKeywords.some(k => name === k.trim());
            });
            return matched.length > 0 ? matched : (autoTrade.tradeType === 'contract'
                ? ['DOGE', 'SHIB', 'PEPE', 'FLOKI', 'BONK', 'WIF', 'ARB', 'OP', 'SUI', 'APT',
                   'NEAR', 'INJ', 'TIA', 'FET', 'RNDR', 'AAVE', 'UNI', 'LDO', 'PENDLE', 'ORDI'].map(s => s + '-USDT-SWAP')
                : ['DOGE', 'SHIB', 'PEPE', 'FLOKI', 'BONK', 'WIF', 'ARB', 'OP', 'SUI', 'APT',
                   'NEAR', 'INJ', 'TIA', 'FET', 'RNDR', 'AAVE', 'UNI', 'LDO', 'PENDLE', 'ORDI'].map(s => s + '-USDT'));
        }

        // 切换分类选中状态（多选）
        function toggleCategory(category) {
            // [2026-09-06] 分类单选: 点击分类只保留这一个(再点取消), 不与其他分类叠加
            const idx = autoTrade.selectedCategories.indexOf(category);
            if (idx >= 0 && autoTrade.selectedCategories.length === 1) {
                autoTrade.selectedCategories = [];
            } else {
                autoTrade.selectedCategories = [category];
            }
            updateSymbolsByCategories();
        }

        // 根据选中的分类合并币种列表
        async function updateSymbolsByCategories() {
            if (autoTrade.selectedCategories.length === 0) {
                autoTrade.symbols = [];
                onAutoTradeSymbolsChange(autoTrade.symbols);
                return;
            }
            const allSymbols = new Set();
            if ((autoTrade.selectedCategories.includes('z1_pf14') &&
                !(smartCoinsMeta.value && smartCoinsMeta.value.categories && smartCoinsMeta.value.categories.z1_pf14)) ||
                (autoTrade.selectedCategories.includes('z1_stable') &&
                !(smartCoinsMeta.value && smartCoinsMeta.value.categories && smartCoinsMeta.value.categories.z1_stable)) ||
                (autoTrade.selectedCategories.includes('z2_pf14') &&
                !(smartCoinsMeta.value && smartCoinsMeta.value.categories && smartCoinsMeta.value.categories.z2_pf14))) {
                await loadSmartCoins();  // [2026-09-05] 竞态修复: Z1分类依赖 smart_coins.json, 未加载完先等
            }
            for (const cat of autoTrade.selectedCategories) {
                let syms = [];
                if (cat === 'pf14' || cat === 'ml_pf14') syms = await getPf14Symbols();
                else if (cat === 'z1_pf14') syms = getZ1Symbols();
                else if (cat === 'z1_stable') syms = getZ1StableSymbols();  // [2026-09-06] 三窗信号稳定币
                else if (cat === 'z2_pf14') syms = getZ2Symbols();  // [2026-09-06] Z2长窗模型 OOS PF14 104币
                syms.forEach(s => allSymbols.add(s));
            }
            autoTrade.symbols = [...allSymbols];
            autoTrade.scanAll = false;  // [2026-09-03] 选分类=只扫分类内币种(非全选)
            onAutoTradeSymbolsChange(autoTrade.symbols);
            addLog('info', `已选择 ${autoTrade.symbols.length} 个币种（${autoTrade.selectedCategories.length}个分类）`);
        }

        // 高胜率币种（回测100%胜率+高胜率）
        function getHighWinSymbols() {
            const highWinSymbols = [
                'SOL', 'XRP', 'ADA', 'AVAX', 'DOT', 'APT', 'ARB', 'TIA', 'INJ', 'FIL',
                'COMP', 'PEPE', 'BONK', 'PENDLE', 'MANA', 'SAND', 'AXS', 'HBAR', 'YFI',
                'UMA', 'SUSHI', 'LRC', 'BLUR', 'NMR', 'MASK', 'LINK', 'ZRX', 'THETA',
                'FLOKI', 'BCH', 'UNI', 'DOGE'
            ];
            const sourceList = autoTrade.tradeType === 'contract'
                ? highWinSymbols.map(s => s + '-USDT-SWAP')
                : highWinSymbols.map(s => s + '-USDT');
            return sourceList;
        }

        // 优势币（200币回测验证做多做空都赚的币）
        function getAdvantageSymbols() {
            const advantageSymbols = [
                'RIVER', 'PIPPIN', 'ENA', 'ORDI', 'APR', 'RLS', 'APE', 'AGLD',
                'KAT', 'POET', 'WET', '0G', 'DOOD', 'ME', 'CIEN', 'WAL',
                'PARTI', 'POPCAT', 'EDGE', 'VIRTUAL', 'UVXY', 'OSCR', 'AT', 'KGEN',
                'AI', 'GRT', 'PLUME', 'MAGIC', 'SUI', 'PNUT', 'PIEVERSE', 'AAOI',
                'MOODENG', 'DOT', 'MASK', 'WCT', 'RVN', 'ALAB', 'APT', 'LINEA',
                'DELL', 'RENDER', 'XRP', 'WLFI', 'DKNG', 'AEVO', 'ANIME', 'ETC',
                'IRYS', 'XAG', 'LAYER', 'CHIP', 'USAR', 'DASH', 'CGNX', 'HYPE',
                'KMNO', 'COAI', 'MANA', '1INCH', 'ROBO', 'CRO', 'FLOW', 'LUNA',
                'PROS', 'RSR', 'QCOM', 'AMAT', 'QTUM', 'VRT', 'LTC', 'CSCO',
                'PEPE', 'CFX', 'USELESS', 'ANTHROPIC', 'KLAC', 'UMA', 'VANA', 'WOO',
                'AIXBT', 'LRCX', 'XPT', 'BTC', 'AMD', 'UNH', 'RAM', 'LPT',
                'PENDLE', 'JNJ', 'ROK', 'TTWO'
            ];
            const sourceList = autoTrade.tradeType === 'contract'
                ? advantageSymbols.map(s => s + '-USDT-SWAP')
                : advantageSymbols.map(s => s + '-USDT');
            return sourceList;
        }

        // 精选币（MR策略回测TOP20最优币种）
        function getTop20Symbols() {
            const top20Symbols = [
                'CRCL', 'COAI', 'LINEA', '0G', 'KORU', 'APE', 'DOOD', 'DASH',
                'FIL', 'ACU', 'ETC', 'GMX', 'ENA', 'SOL', 'AI', 'ALGO',
                'ASML', 'AEVO', 'DELL', 'AGLD'
            ];
            const sourceList = autoTrade.tradeType === 'contract'
                ? top20Symbols.map(s => s + '-USDT-SWAP')
                : top20Symbols.map(s => s + '-USDT');
            return sourceList;
        }

        // 回测稳赚币（数据源 frontend/smart_coins.json）
        async function loadSmartCoins() {
            try {
                const r = await fetch('smart_coins.json', { cache: 'no-store' });
                if (!r.ok) return;
                const d = await r.json();
                // 兼容两种格式: 顶层 coins 数组 或 categories.ml_pf14.coins
                if (d.coins && Array.isArray(d.coins)) {
                    smartCoins.value = d.coins;
                } else if (d.categories) {
                    const cat = d.categories.ml_pf14 || d.categories.all_pf14 || d.categories.pf14;
                    if (cat && Array.isArray(cat.coins)) {
                        smartCoins.value = cat.coins;
                    }
                }
                smartCoinsMeta.value = d;
            } catch (e) {
                console.warn('smart_coins.json 加载失败', e);
            }
        }

        // 稳赚币分类：显示全部smart_coins.json币种（含排除币，用于分类展示）
        function getSmartSymbols() {
            return smartCoins.value.map(c => c.symbol);
        }
        // [2026-09-05] Z1 OOS PF>=1.4 币 (34维无泄漏模型, 不限仓30天OOS, 观察用)
        function getZ1Symbols() {
            const meta = smartCoinsMeta.value;
            const cat = meta && meta.categories && meta.categories.z1_pf14;
            if (cat && Array.isArray(cat.coins) && cat.coins.length > 0) {
                return cat.coins.map(c => c.symbol);
            }
            return [];
        }

        // [2026-09-06] Z1稳定信号币 (三窗OOS均出信号, 信号层面稳定; 分类数据互斥, 每币只属一个分类)
        function getZ1StableSymbols() {
            const meta = smartCoinsMeta.value;
            const cat = meta && meta.categories && meta.categories.z1_stable;
            if (cat && Array.isArray(cat.coins) && cat.coins.length > 0) {
                return cat.coins.map(c => c.symbol);
            }
            return [];
        }

        // [2026-09-06] Z2长窗模型 OOS PF14 币 (zw45, 104币)
        function getZ2Symbols() {
            const meta = smartCoinsMeta.value;
            const cat = meta && meta.categories && meta.categories.z2_pf14;
            if (cat && Array.isArray(cat.coins) && cat.coins.length > 0) {
                return cat.coins.map(c => c.symbol);
            }
            return [];
        }

        // 获取ML入选币（76币，方向平衡过滤后）
        function getMlFilteredSymbols() {
            const meta = smartCoinsMeta.value;
            const cat = meta && meta.categories && meta.categories.ml_pf14;
            if (cat && Array.isArray(cat.coins) && cat.coins.length > 0) {
                return cat.coins.map(c => c.symbol);
            }
            return smartCoins.value.map(c => c.symbol).filter(s => symbols.value.includes(s));
        }

        // PF≥1.4 币 (ML多分类v6模型筛选) —— [2026-09-03 修复] 从后端 /api/model/symbols 拉权威名单
        // (= symbols_v6.json pf14, 当前200币), 与后端扫描池完全一致; 后端不可达才回退 smart_coins.json。
        async function getPf14Symbols() {
            try {
                const r = await fetch(`${API_BASE}/api/model/symbols`, { cache: 'no-store' });
                if (r.ok) {
                    const d = await r.json();
                    if (Array.isArray(d.symbols) && d.symbols.length > 0) {
                        const sourceList = d.symbols;
                        return autoTrade.tradeType === 'contract'
                            ? sourceList
                            : sourceList.map(s => s.replace('-USDT-SWAP', '-USDT'));
                    }
                }
                console.warn('getPf14Symbols: /api/model/symbols 无数据, 回退 smart_coins.json');
            } catch (e) {
                console.warn('getPf14Symbols: 后端拉取失败, 回退 smart_coins.json', e);
            }
            // 回退: 旧 smart_coins.json
            try {
                const meta = smartCoinsMeta.value;
                if (!meta || !meta.categories) return [];
                const keyOrder = ['all_pf14', 'ml_pf14', 'pf14'];
                for (const key of keyOrder) {
                    const cat = meta.categories[key];
                    if (cat && Array.isArray(cat.coins) && cat.coins.length > 0) {
                        const sourceList = cat.coins.map(c => c.symbol);
                        return autoTrade.tradeType === 'contract'
                            ? sourceList
                            : sourceList.map(s => s.replace('-USDT-SWAP', '-USDT'));
                    }
                }
                if (smartCoins.value && smartCoins.value.length > 0) {
                    const sourceList = smartCoins.value.map(c => c.symbol);
                    return autoTrade.tradeType === 'contract'
                        ? sourceList
                        : sourceList.map(s => s.replace('-USDT-SWAP', '-USDT'));
                }
            } catch (e) {
                console.warn('getPf14Symbols: 回退也失败', e);
            }
            return [];
        }





        // 原三个函数改为toggleCategory调用（保留兼容）
        function selectHotSymbols() { toggleCategory('hot'); }
        function selectMemeSymbols() { toggleCategory('meme'); }
        function selectHighWinSymbols() { toggleCategory('highWin'); }

        // 更新图表（切换技术指标时）
        function updateChart() {
            if (!klineLocked && historicalData.value.length > 0) {
                initKlineChart();
            }
        }
        
        // 运行回测
        async function runBacktest() {
            backtesting.value = true;
            addLog('info', `开始运行 ${selectedStrategy.value} 策略回测...`);
            
            try {
                const response = await fetch(`${API_BASE}/api/backtest`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        symbol: selectedSymbol.value,
                        strategy_name: selectedStrategy.value,
                        initial_capital: portfolio.total_equity
                    })
                });
                
                const data = await response.json();
                
                if (data.error) {
                    throw new Error(data.error);
                }
                
                backtestResult.value = data;
                addLog('success', `回测完成 - 总收益: ${data.total_return}%, 夏普比率: ${data.sharpe_ratio}`);
                
                nextTick(() => {
                    if (data.equity_curve) {
                        equityInstance = initEquityChart(equityChart.value, equityInstance, data.equity_curve);
                    }
                });
            } catch (error) {
                addLog('error', `回测失败: ${error.message}`);
                ElMessage.error(`回测失败: ${error.message}`);
            } finally {
                backtesting.value = false;
            }
        }
        
        // 运行详细回测
        async function runDetailedBacktest() {
            backtesting.value = true;
            addLog('info', `开始运行详细回测: ${backtestForm.symbol} - ${backtestForm.strategy}`);
            
            try {
                const response = await fetch(`${API_BASE}/api/backtest`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        symbol: backtestForm.symbol,
                        strategy_name: backtestForm.strategy,
                        initial_capital: backtestForm.capital
                    })
                });
                
                const data = await response.json();
                
                if (data.error) {
                    throw new Error(data.error);
                }
                
                backtestResult.value = data;
                addLog('success', '详细回测完成');
                
                nextTick(() => {
                    if (data.equity_curve) {
                        detailedEquityInstance = initEquityChart(detailedEquityChart.value, detailedEquityInstance, data.equity_curve);
                    }
                });
            } catch (error) {
                addLog('error', `回测失败: ${error.message}`);
                ElMessage.error(`回测失败: ${error.message}`);
            } finally {
                backtesting.value = false;
            }
        }
        
        // 执行交易
        async function executeTrade(side) {
            trading.value = true;
            const symbol = tradeForm.symbol || selectedSymbol.value;
            const sideText = side === 'buy' ? '买入' : '卖出';
            addLog('info', `正在${sideText} ${symbol}...`);
            
            try {
                const response = await fetch(`${API_BASE}/api/trade`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        symbol: symbol,
                        side: side,
                        size: tradeForm.quantity,
                        price: tradeForm.orderType === 'limit' ? tradeForm.price : '',
                        order_type: tradeForm.orderType
                    })
                });
                
                const data = await response.json();
                
                if (data.success) {
                    addLog('success', `${sideText}成功: ${tradeForm.quantity} ${symbol}`);
                    ElMessage.success(`${sideText}成功!`);
                    
                    tradeHistory.value.unshift({
                        time: new Date().toLocaleString('zh-CN'),
                        symbol: symbol,
                        side: side,
                        quantity: tradeForm.quantity,
                        price: (currentPrice.value||0).toFixed(2),
                        status: 'filled'
                    });
                } else {
                    throw new Error(data.message || data.detail || '交易失败');
                }
            } catch (error) {
                addLog('error', `交易失败: ${error.message}`);
                ElMessage.error(`交易失败: ${error.message}`);
            } finally {
                trading.value = false;
            }
        }
        
        // 卖出持仓
        function sellHolding(holding) {
            tradeForm.symbol = holding.symbol;
            tradeForm.side = 'sell';
            tradeForm.quantity = holding.quantity;
            activeTab.value = 'trading';
            addLog('info', `准备卖出 ${holding.symbol}`);
        }
        
        // 刷新数据
        function refreshData() {
            addLog('info', '刷新数据...');
            klineLocked = true;
            loadData().then(() => {
                klineLocked = false;
            });
        }
        
        // 清空日志
        function clearLogs() {
            logs.value = [];
            addLog('info', '日志已清空');
        }
        
        // 加载系统监控数据 + 延迟统计
        async function loadMonitorStats() {
            const t0 = performance.now();
            try {
                const res = await fetch(`${API_BASE}/api/monitor/stats`);
                const data = await res.json();
                const restLatency = Math.round(performance.now() - t0);
                monitor.latency.rest = restLatency;
                if (data.ws) monitor.ws = data.ws;
                if (data.engine) monitor.engine = data.engine;
                if (data.cache) monitor.cache = data.cache;
                // WS延迟：用WS时间戳差
                const selSym = selectedSymbol.value;
                if (selSym && realtimePrices.value[selSym] && realtimePrices.value[selSym]._server_ts) {
                    const wsLat = Date.now() - realtimePrices.value[selSym]._server_ts;
                    monitor.latency.ws = Math.max(0, wsLat);
                }
                // 延迟历史（保留60个点）
                monitor.latencyHistory.ws.push(monitor.latency.ws);
                monitor.latencyHistory.rest.push(restLatency);
                if (monitor.latencyHistory.ws.length > 60) monitor.latencyHistory.ws.shift();
                if (monitor.latencyHistory.rest.length > 60) monitor.latencyHistory.rest.shift();
            } catch (e) {}
            
            // 获取ML监控数据
            try {
                const mlRes = await fetch(`${API_BASE}/api/ml/stats`);
                const mlData = await mlRes.json();
                Object.assign(mlStats, mlData);
            } catch (e) {}
        }
        
        // 监控轮询每2秒刷新
        let monitorPollTimer = setInterval(loadMonitorStats, 5000);
        
        let intentionalClose = false;
        let _wsReconnectAttempt = 0;
        let statusPollTimer = null;
        let scanPollTimer = null;
        let accountPollTimer = null;
        let tickersPollTimer = null;
        let selectedCoinPollTimer = null;
        let logPollTimer = null;

        // WS 优先标记：记录每个币种最后通过WS接收更新的时间戳（毫秒）
        const _lastWsUpdate = {};

        // 10个热门币：始终优先WS订阅，保证毫秒级
        const HOT_SYMBOLS = [
            'BTC-USDT', 'ETH-USDT', 'SOL-USDT', 'DOGE-USDT', 'XRP-USDT',
            'PEPE-USDT', 'SUI-USDT', 'ARB-USDT', 'WIF-USDT', 'AVAX-USDT'
        ];

        // 订阅需要实时价格的币种：选中币种 + 持仓 + 热门币（上限20个）
        let _lastSubscribedKey = '';
        function _subscribeAllSymbols() {
            if (!ws || ws.readyState !== WebSocket.OPEN) return;
            const syms = new Set();
            // 1. 当前选中交易对（必须毫秒级）
            syms.add(selectedSymbol.value);
            // 2. 所有持仓币种（有仓位必须毫秒级）
            // holdings.symbol 是币种名如 "ETH"，需要加 "-USDT"
            holdings.value.forEach(h => {
                if (h.quantity > 0 && h.symbol && h.symbol !== 'USDT') {
                    syms.add(h.symbol + '-USDT');
                }
            });
            // contractPositions key 已是 "ETH-USDT" 格式，只需加 "-SWAP" 后缀
            Object.keys(autoTrade.contractPositions).forEach(s => {
                if (!s.endsWith('-SWAP')) {
                    syms.add(s + '-SWAP');
                } else {
                    syms.add(s);
                }
            });
            // 3. 热门币（仪表盘价格展示区需要）
            HOT_SYMBOLS.forEach(s => syms.add(s));
            // 控制总数 ≤ 20（OKX超过20会批量推送导致延迟）
            const all = [...syms];
            const final = all.length > 20 ? all.slice(0, 20) : all;
            const key = final.sort().join(',');
            if (key === _lastSubscribedKey) return;
            _lastSubscribedKey = key;
            ws.send(JSON.stringify({ action: 'subscribe', symbols: final }));
        }
        
        // 加载所有币种价格（REST API批量获取，作为WS的补充）
        // WS优先机制：若某币种1秒内有WS更新，则跳过REST写入，防止毫秒级数据被覆盖
        async function loadAllTickers() {
            try {
                const res = await fetch(`${API_BASE}/api/data/tickers`);
                const tickers = await res.json();
                const now = Date.now();
                const newPrices = { ...realtimePrices.value };
                let changed = false;
                for (const [sym, data] of Object.entries(tickers)) {
                    // 若1秒内有WS推送更新，跳过REST覆盖
                    if (_lastWsUpdate[sym] && now - _lastWsUpdate[sym] < 1000) continue;
                    newPrices[sym] = {
                        symbol: sym, price: data.price,
                        open_24h: data.open, high_24h: data.high,
                        low_24h: data.low, volume_24h: data.volume,
                        change_pct: data.change_pct
                    };
                    changed = true;
                }
                if (changed) realtimePrices.value = newPrices;
            } catch (e) {}
        }
        
        // 快速轮询选中币种（每1秒），确保仪表盘价格实时
        async function pollSelectedCoin() {
            const sym = selectedSymbol.value;
            if (!sym) return;
            // 若1秒内有WS更新，跳过
            if (_lastWsUpdate[sym] && Date.now() - _lastWsUpdate[sym] < 1000) return;
            try {
                const res = await fetch(`${API_BASE}/api/data/realtime/${sym}`);
                const data = await res.json();
                if (data.error) return;
                const newPrices = { ...realtimePrices.value };
                newPrices[sym] = {
                    symbol: sym, price: data.close,
                    open_24h: data.open, high_24h: data.high,
                    low_24h: data.low, volume_24h: data.volume,
                    turnover_24h: data.turnover,
                    change_pct: data.open > 0 ? ((data.close - data.open) / data.open * 100) : 0,
                    timestamp: Date.now()
                };
                realtimePrices.value = newPrices;
            } catch (e) {}
        }
        
        // WebSocket连接
        function connectWebSocket() {
            const wsUrl = `${window.location.protocol === "https:" ? "wss:" : "ws:"}//${window.location.host}/ws`;
            addLog('info', `连接WebSocket: ${wsUrl}`);
            intentionalClose = false;
            
            try {
                ws = new WebSocket(wsUrl);
            } catch (e) {
                addLog('error', `WebSocket创建失败: ${e.message}`);
                return;
            }
            
            // 超时检测：5秒内onopen不触发则报错
            const openTimeout = setTimeout(() => {
                if (ws && ws.readyState === WebSocket.CONNECTING) {
                    addLog('error', 'WebSocket握手超时，请检查WS服务器(8765端口)');
                    ws.close();
                }
            }, 5000);
            
            ws.onopen = () => {
                clearTimeout(openTimeout);
                wsConnected.value = true;
                _wsReconnectAttempt = 0; // 重置重连计数
                console.log('[WS] 连接成功! readyState=' + ws.readyState);
                addLog('success', 'WebSocket连接成功');
                // REST轮询始终运行（WS只覆盖10个热门币，REST提供全量299币价格）
                // 订阅所有需要实时更新的币种
                _subscribeAllSymbols();
            };
            
            ws.onmessage = (event) => {
                try {
                    const msg = JSON.parse(event.data);
                    console.log('[WS] 收到消息 type=' + msg.type);

                    if (msg.type === 'init') {
                        // 初始化数据
                        realtimePrices.value = msg.data;
                        updateCurrentPrice();
                    } else if (msg.type === 'tick_batch' || msg.type === 'tick') {
                        // 批量tick数据（更新所有收到的币种价格）
                        const ticks = msg.type === 'tick_batch' ? msg.data : { [msg.data.symbol]: msg.data };
                        const now = Date.now();
                        // 直接替换整个对象，确保Vue响应式触发
                        const newPrices = { ...realtimePrices.value };
                        for (const [symbol, ticker] of Object.entries(ticks)) {
                            newPrices[symbol] = ticker;
                            _lastWsUpdate[symbol] = now;  // 标记WS更新时间
                        }
                        realtimePrices.value = newPrices;
                        // DEBUG: 验证数据流到UI
                        const _sel = selectedSymbol.value;
                        const _tk = newPrices[_sel];
                        const _cp = _tk ? _tk.price : 'N/A';
                        console.log(`[WS-DEBUG] selected=${_sel} tickerPrice=${_cp} totalCoins=${Object.keys(ticks).length} realtimePricesKeys=${Object.keys(newPrices).length}`);
                        // computed属性(currentPrice, highPrice等)会自动从realtimePrices派生，无需手动同步
                        // 批量更新仪表盘持仓
                        holdings.value.forEach(h => {
                            const ticker = realtimePrices.value[h.symbol + '-USDT'] || realtimePrices.value[h.symbol + '-USDT-SWAP'] || realtimePrices.value[h.symbol];
                            if (ticker) {
                                h.current_price = ticker.price;
                                h.market_value = h.quantity * ticker.price;
                                if (h.avg_cost > 0) {
                                    h.unrealized_pnl = (ticker.price - h.avg_cost) * h.quantity;
                                    h.unrealized_pnl_pct = ((ticker.price - h.avg_cost) / h.avg_cost * 100);
                                }
                            }
                        });
                        // 批量更新仪表盘合约持仓
                        portfolio.positions.forEach(p => {
                            const pBase = p.symbol.replace('-USDT-SWAP', '').replace('-USDT', '');
                            const ticker = realtimePrices.value[pBase + '-USDT-SWAP'] || realtimePrices.value[pBase + '-USDT'];
                            if (ticker) {
                                p.current_price = ticker.price;
                                const entryPx = p.avgPrice || 0;
                                if (entryPx > 0) {
                                    p.upl = p.side === 'long'
                                        ? (ticker.price - entryPx) * p.size
                                        : (entryPx - ticker.price) * p.size;
                                }
                            }
                        });
                        // 批量更新自动交易合约持仓
                        for (const [baseSym, pos] of Object.entries(autoTrade.contractPositions)) {
                            const ticker = realtimePrices.value[baseSym + '-USDT-SWAP'] || realtimePrices.value[baseSym + '-USDT'];
                            if (ticker) {
                                pos.current_price = ticker.price;
                                const entryPx = pos.entry_price || 0;
                                const size = pos.size || 0;
                                const ctVal = pos.ct_val || 1;
                                if (entryPx > 0 && size > 0) {
                                    pos.upl = pos.side === 'long'
                                        ? (ticker.price - entryPx) * size * ctVal
                                        : (entryPx - ticker.price) * size * ctVal;
                                    pos.pnl_pct = pos.side === 'long'
                                        ? ((ticker.price - entryPx) / entryPx * 100)
                                        : ((entryPx - ticker.price) / entryPx * 100);
                                }
                            }
                        }
                    } else if (msg.type === 'subscribed') {
                            addLog('info', `已订阅: ${msg.symbols.join(', ')}`);
                        } else if (msg.type === 'engine_log') {
                            // 引擎交易日志直接展示在系统日志中（绿色 highlight）
                            const levelMap = { success: 'success', warning: 'warning', error: 'error', info: 'info' };
                            const logLevel = levelMap[msg.level] || 'success';
                            addLog(logLevel, msg.time + ' ' + msg.message);
                        }
                } catch (e) {
                    console.error('WebSocket消息解析错误:', e);
                }
            };
            
            ws.onerror = (error) => {
                console.log('[WS] 错误:', error);
                addLog('error', 'WebSocket错误');
                console.error('WebSocket错误:', error);
            };
            
            ws.onclose = () => {
                clearTimeout(openTimeout);
                wsConnected.value = false;
                // REST轮询始终运行，WS断开不影响全量价格更新
                if (!intentionalClose) {
                    _wsReconnectAttempt++;
                    const delay = Math.min(5000 * Math.pow(1.5, _wsReconnectAttempt - 1), 60000);
                    addLog('warning', `WebSocket连接断开，${Math.round(delay/1000)}秒后重连... (第${_wsReconnectAttempt}次)`);
                    setTimeout(() => {
                        if (!wsConnected.value && !intentionalClose) {
                            connectWebSocket();
                        }
                    }, delay);
                }
            };
        }
        
            // 更新当前价格（computed属性已自动从realtimePrices派生，无需手动同步）
            function updateCurrentPrice() {
                // no-op: currentPrice等已改为computed()，自动响应realtimePrices变化
            }
        
        // 订阅交易对
        function subscribeSymbol(symbol) {
            if (ws && ws.readyState === WebSocket.OPEN) {
                ws.send(JSON.stringify({
                    action: 'subscribe',
                    symbols: [symbol]
                }));
            }
        }
        
        // 断开WebSocket
        function disconnectWebSocket() {
            intentionalClose = true;
            if (ws) {
                ws.close();
                ws = null;
            }
        }
        
        // 窗口大小改变时重绘图表
        function handleResize() {
            if (klineInstance) klineInstance.resize();
            if (indicatorInstance) indicatorInstance.resize();
            if (equityInstance) equityInstance.resize();
            if (detailedEquityInstance) detailedEquityInstance.resize();
            if (portfolioInstance) portfolioInstance.resize();
        }
        
        onMounted(async () => {
            console.log('onMounted called');
            window.addEventListener('resize', handleResize);
            
            addLog('info', '系统初始化中...');
            
            // 并行加载：交易对列表、全部价格、账户信息、引擎状态互不依赖
            // 检查是否需要首次设置
        await checkSetup();
        // 弹窗打开时也加载数据（用户可以点设置按钮手动打开）
        
        console.log('Loading initial data in parallel...');
            await Promise.all([
                loadSmartCoins().catch(e => console.warn('loadSmartCoins failed:', e)),
                loadSymbolsByType(marketType.value).then(() => {
                    // 合约模式时同步更新autoTrade.symbols
                    // 优先用localStorage持久化的选择，避免刷新后回到默认5个币
                    if (marketType.value === 'contract' && symbols.value.length > 0) {
                        const saved = JSON.parse(localStorage.getItem('autoTradeSymbols') || '[]');
                        if (saved.length > 0) {
                            autoTrade.symbols = saved;
                        } else {
                            autoTrade.symbols = symbols.value;
                            localStorage.setItem('autoTradeSymbols', JSON.stringify(autoTrade.symbols));
                        }
                    }
                }).catch(e => console.error('loadSymbols failed:', e)),
                loadAllTickers().catch(e => console.error('loadAllTickers failed:', e)),
                loadAccountInfo(true).catch(e => console.error('loadAccountInfo failed:', e)),
                loadPortfolio(true).catch(e => console.error('loadPortfolio failed:', e)),
                autoLoadKline().catch(e => console.error('autoLoadKline failed:', e)),
                // 立即加载portfolio数据
                fetch(`${API_BASE}/api/portfolio`).then(r=>r.json()).then(d => {
                    portfolio.total_equity = d.total_equity || 0;
                    portfolio.trading_equity = d.trading_equity || 0;
                    portfolio.funding_equity = d.funding_equity || 0;
                    if (d.positions) portfolio.positions = d.positions;
                }).catch(e => console.error('portfolio preload failed:', e)),
                fetch(`${API_BASE}/api/autotrade/status`).then(r => r.json()).then(engineData => {
                    autoTrade.running = engineData.running || false;
                    autoTrade.pnl = engineData.pnl || 0;
                    autoTrade.trades = engineData.trades || 0;
                    autoTrade.realtime = engineData.realtime || false;
                    autoTrade.positions = engineData.positions || {};
                    autoTrade.contractPositions = engineData.contractPositions || {};
                    autoTrade.contractPnl = engineData.contractPnl || 0;
                    autoTrade.contractTrades = engineData.contractTrades || 0;
                    autoTrade.contractWinRate = engineData.contractWinRate || 0;
                    autoTrade.monitoredSymbols = engineData.monitoredSymbols || 0;
                    autoTrade.activeSignals = engineData.activeSignals || 0;
                    autoTrade.lastScanTime = engineData.lastScanTime || '未扫描';
                    autoTrade.regime = engineData.regime || { dominant: 'unknown', detail: {}, total: 0 };
                    autoTrade.tradeLog = engineData.tradeLog || [];
                    autoTrade.winRate = engineData.winRate || 0;
                    autoTrade.recentTrades = engineData.recentTrades || [];
                    autoTrade.totalEquity = engineData.totalEquity || 0;
                    autoTrade.balance = engineData.balance || 0;
                    console.log('Engine status synced:', autoTrade.running);
                }).catch(e => console.error('Engine status sync failed:', e))
            ]);
            
            // 启动定时器
            if (!tickersPollTimer) {
                tickersPollTimer = setInterval(loadAllTickers, 5000); // 3秒轮询兜底（WS正常时数据被WS覆盖）
            }
            if (!selectedCoinPollTimer) {
                selectedCoinPollTimer = setInterval(pollSelectedCoin, 5000); // 1秒轮询选中币种详情
            }
            
            // 加载历史数据（需要symbols先加载完）
            console.log('Loading historical data...');
            await loadData().catch(e => console.error('loadData failed:', e));
            
            // 连接WebSocket
            console.log('Connecting WebSocket...');
            connectWebSocket();

            // 页面加载就订阅默认币种的实时数据
            onAutoTradeSymbolsChange(autoTrade.symbols);
            
            // 启动自动交易状态轮询
            statusPollTimer = setInterval(async () => {
                try {
                    const res = await fetch(`${API_BASE}/api/autotrade/status`);
                    const data = await res.json();
                    autoTrade.running = data.running || false;
                    autoTrade.pnl = data.pnl || 0;
                    // 引擎运行时用引擎数据，停止时用OKX数据
                    if (data.running) {
                        autoTrade.balance = data.balance || 0;
                        autoTrade.totalEquity = data.totalEquity || 0;
                    }
                    autoTrade.trades = data.trades || 0;
                    autoTrade.winRate = data.winRate || 0;
                    autoTrade.recentTrades = data.recentTrades || [];
                    autoTrade.positions = data.positions || {};
                    // 引擎运行时用引擎数据，停止时用OKX数据（由loadAccountInfo更新）
                    if (data.running) {
                        autoTrade.contractPositions = data.contractPositions || {};
                        autoTrade.contractPnl = data.contractPnl || 0;
                        autoTrade.contractTrades = data.contractTrades || 0;
                    }
                    // 注意：引擎停止时，contractPositions由loadAccountInfo函数从OKX同步
                    autoTrade.contractWinRate = data.contractWinRate || 0;
                    autoTrade.monitoredSymbols = data.monitoredSymbols || 0;
                    autoTrade.activeSignals = data.activeSignals || 0;
                    autoTrade.lastScanTime = data.lastScanTime || '未扫描';
                    autoTrade.regime = data.regime || { dominant: 'unknown', detail: {}, total: 0 };
                    autoTrade.tradeLog = data.tradeLog || [];
                    // 引擎运行中时同步引擎配置
                    if (data.running) {
                        // tradeType: 用户在前端选什么就是什么，不从API覆盖
                        // if (data.tradeType) autoTrade.tradeType = data.tradeType;
                        // leverage和marginMode: 用户在前端选什么就是什么，不从API覆盖
                        // if (data.leverage) autoTrade.leverage = data.leverage;
                        // if (data.marginMode) autoTrade.marginMode = data.marginMode;
                    }
                } catch (e) {
                    // 静默失败
                }
            }, 5000);
            
            // 启动市场扫描结果轮询（实时模式5秒，轮询模式30秒）
            scanPollTimer = setInterval(async () => {
                if (autoTrade.running) {
                    try {
                        const scanRes = await fetch(`${API_BASE}/api/autotrade/scan`);
                        const scanData = await scanRes.json();
                        autoTrade.scanResults = scanData.results || [];
                    } catch (e) {
                        // 静默失败
                    }
                }
            }, autoTrade.realtime ? 5000 : 30000);

            // 启动账户信息实时同步（每10秒刷新）
            // 合约持仓每2秒更新（引擎停止时实时显示OKX数据）
            accountPollTimer = setInterval(async () => {
                try {
                    await loadPortfolio(true);
                    if (!autoTrade.running) {
                        autoTrade.balance = portfolio.trading_equity;
                    }
                } catch (e) {}
                try {
                    await loadAccountInfo(true);
                } catch (e) {}
            }, 5000);
            
            // 独立的高频日志轮询（每1秒，轻量API只拉日志）
            logPollTimer = setInterval(async () => {
                try {
                    const res = await fetch(`${API_BASE}/api/autotrade/log`);
                    const data = await res.json();
                    if (data.tradeLog) {
                        autoTrade.tradeLog = data.tradeLog;
                    }
                } catch (e) {}
            }, 5000);

            addLog('success', '系统初始化完成');
            addLog('info', `数据源: OKX (WebSocket实时推送, 账户每10秒同步)`);
            console.log('Initialization complete');
        });
        
        // 组件卸载时断开WebSocket
        onUnmounted(() => {
            disconnectWebSocket();
            window.removeEventListener('resize', handleResize);
            clearInterval(statusPollTimer);
            clearInterval(scanPollTimer);
            clearInterval(accountPollTimer);
            clearInterval(tickersPollTimer);
            clearInterval(selectedCoinPollTimer);
            clearInterval(logPollTimer);
        });
        
        return {
            activeTab,
            symbols,
            selectedSymbol,
            selectedStrategy,
            chartInterval,
            chartIndicators,
            logFilter,
            symbolSearch,
            marketType,
            showSetup,
            setupLoading,
            setupError,
            setupForm,
            submitSetup,
            filteredSymbols,
            backtesting,
            trading,
            loading,
            pageLoading,
            currentPrice,
            priceChange,
            priceChangeAmount,
            openPrice,
            highPrice,
            lowPrice,
            volume,
            turnover,
            historicalData,
            strategies,
            tradeForm,
            backtestForm,
            portfolio,
            holdings,
            accountInfo,
            accountDetails,
            accountPositions,
            pendingOrders,
            autoTrade,
            tradeHistory,
            tradeHistoryRecords,
            tradeStats,
            tradeAnalysis,
            equityChartRef,
            loadTradeHistory,
            loadTradeAnalysis,
            backtestResult,
            logs,
            recentLogs,
            filteredLogs,
            klineChart,
            indicatorChart,
            equityChart,
            detailedEquityChart,
            portfolioChart,
            wsConnected,
            realtimePrices,
            formatVolume,
            formatMarketCap,
            scanRowClass,
            getCurrentPrice,
            getPriceChange,
            getPnlPct,
            loadData,
            loadPortfolio,
            loadAccountInfo,
            cancelOrder,
            closeContractPosition,
            loadAutoTradeStatus,
            doTransfer,
            transferAll,
            sellAllCoins,
            sellAllLoading,
            transferForm,
            transferLoading,
            toggleAutoTrade,
            restartServer,
            onAutoTradeSymbolsChange,
            onAutoTradeTypeChange,
            onModeChange,
            contractSymbolSearch,
            filteredContractSymbols,
            toggleSymbol,
            removeSymbol,
            selectAllSymbols,
            clearAllSymbols,
            selectHotSymbols,
            selectMemeSymbols,
            selectHighWinSymbols,
            toggleCategory,
            getAdvantageSymbols,
            getSmartSymbols,
            smartCoins,
            smartCoinsMeta,
            loadSmartCoins,
            updateSymbolsByCategories,
            onIntervalChange,
            onMarketTypeChange,
            handleTabChange,
            onSymbolChange,
            selectStrategy,
            updateChart,
            runBacktest,
            runDetailedBacktest,
            executeTrade,
            sellHolding,
            refreshData,
            clearLogs,
            loadMonitorStats,
            connectWebSocket,
            disconnectWebSocket,
            latencyClass,
            monitor,
            mlStats
        };
    }
});

// 注册Element Plus
app.use(ElementPlus);

// 注册图标
for (const [key, component] of Object.entries(ElementPlusIconsVue)) {
    app.component(key, component);
}

// 挂载应用
app.mount('#app');
