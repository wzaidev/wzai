package chatutils

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// builtinPinyinTable 是内置常用字同音表，格式为 "拼音:汉字|拼音:汉字"。
//
// Python 版通过 pypinyin 遍历 U+4E00..U+9FFF 生成完整映射；
// Go 版没有 CGO/第三方拼音库，因此内置高频字表，
// 并允许通过 LoadTypoData 从 depends-data/pinyin_dict.json 装载完整数据。
const builtinPinyinTable = "" +
	"a:啊阿|ai:爱艾唉矮|an:安按暗案|ang:昂|ao:奥熬傲|" +
	"ba:把八巴拔吧爸|bai:白百拜摆败|ban:半办班般板版|bang:帮棒榜邦|bao:包抱报保宝暴|" +
	"bei:被北背倍杯悲|ben:本奔笨|beng:蹦|bi:比笔必毕币闭鼻|bian:边变便遍编|biao:表标彪|" +
	"bie:别憋|bin:宾滨|bing:并病冰兵饼|bo:波播博伯脖|bu:不部步布补捕|" +
	"ca:擦|cai:才菜猜彩财|can:参餐残惨|cao:草操曹|ce:测策侧|" +
	"ceng:层曾|cha:查茶差插|chan:产缠|chang:长常场唱厂|chao:超朝吵|che:车彻|chen:陈沉晨|" +
	"cheng:成城程称承|chi:吃持迟尺|chong:冲重虫|chou:抽愁丑|chu:出处初除楚|" +
	"chuan:传穿船|chuang:创床窗|chui:吹垂|chun:春纯|ci:次此词刺|cong:从聪|" +
	"cu:粗促|cuo:错措|da:大打达答|dai:带代待袋戴|dan:但单担蛋淡|dang:当党挡|" +
	"dao:到道倒刀岛|de:的得德|deng:等灯登|di:地第低底弟|dian:点电店典|diao:掉调钓|" +
	"die:跌爹叠|ding:定顶丁订|dong:动东懂冬|dou:都豆斗|du:读度独毒|duan:段短断|" +
	"dui:对队堆|duo:多夺朵|e:饿额鹅恶|en:恩|er:而二耳儿|" +
	"fa:发法罚|fan:反饭犯烦|fang:方放房防|fei:非飞费肥|fen:分份粉奋|feng:风封丰疯|" +
	"fo:佛|fu:服副福富夫付|gai:该改盖|gan:干感赶敢|gang:刚钢岗|gao:高告搞|" +
	"ge:个各格歌哥|gei:给|gen:跟根|geng:更耕|gong:工公共功|gou:够狗构|" +
	"gu:古故顾谷|gua:挂瓜刮|guai:怪乖|guan:关管观官|guang:光广|gui:贵归鬼规|" +
	"guo:过国果锅|ha:哈|hai:还海害孩|han:汉含喊寒|hang:行航|hao:好号毫|" +
	"he:和喝合河何|hei:黑嘿|hen:很恨狠|heng:横|hong:红洪|hou:后厚候|" +
	"hu:湖呼护户|hua:话化花画|huai:坏怀|huan:换还环欢|huang:黄皇慌|hui:会回灰挥|" +
	"hun:混婚|huo:或活火货|ji:几机及级记|jia:家加假价|jian:见件间建|" +
	"jiang:将讲江|jiao:叫教交脚|jie:接解姐街|jin:进近金今|jing:经京精静|" +
	"jiu:就九久酒|ju:局据句举|juan:卷捐|jue:觉决绝|jun:军均|" +
	"ka:卡咖|kai:开凯|kan:看砍|kang:抗康|kao:考靠|ke:可科克课|" +
	"ken:肯|kong:空控|kou:口扣|ku:苦哭库|kua:夸跨|kuai:快块|" +
	"kuan:宽款|kuang:狂况|kui:亏愧|kun:困昆|kuo:扩阔|" +
	"la:拉啦辣|lao:老劳|le:了乐|lei:类累泪|leng:冷|li:里理力立|" +
	"lian:连脸练|liang:两量亮|liao:聊料|lie:列烈|lin:林临|ling:零领另|" +
	"liu:六流留|long:龙隆|lou:楼漏|lu:路录露|lv:绿旅律|" +
	"luan:乱|lue:略|lun:论轮|luo:落罗|ma:吗妈马嘛|mai:买卖麦|" +
	"man:满慢|mang:忙盲|mao:毛猫冒|me:么|mei:没每美妹|men:们门闷|" +
	"meng:梦猛|mi:米密迷|mian:面免棉|miao:秒妙|mie:灭|min:民敏|" +
	"ming:名明命|mo:摸魔模|mou:某谋|mu:木目母|" +
	"na:那拿哪|nai:奶耐|nan:难男南|nao:脑闹|ne:呢|nei:内|" +
	"neng:能|ni:你尼泥|nian:年念|niang:娘|niao:鸟尿|ning:宁凝|" +
	"niu:牛扭|nong:农弄|nu:努怒|nv:女|nuan:暖|nuo:诺挪|" +
	"ou:欧偶|pa:怕爬|pai:排拍牌|pan:盘判盼|pang:旁胖|pao:跑炮|" +
	"pei:陪配|pen:喷盆|peng:朋碰|pi:皮批疲|pian:片偏|piao:票飘|" +
	"pin:品拼|ping:平评瓶|po:破婆|pu:普铺|" +
	"qi:起其气七|qian:前钱千|qiang:强抢墙|qiao:桥巧敲|qie:切且|" +
	"qin:亲琴勤|qing:请情青|qiong:穷|qiu:求球秋|qu:去取区|" +
	"quan:全权圈|que:却缺|qun:群|ran:然染|rang:让|rao:绕扰|" +
	"re:热|ren:人认任|ri:日|rong:容荣|rou:肉柔|ru:如入乳|" +
	"ruan:软|rui:瑞|run:润|ruo:若弱|sa:撒|sai:赛塞|" +
	"san:三散|sang:桑嗓|sao:扫骚|se:色|sen:森|sha:杀沙|" +
	"shan:山善闪|shang:上商伤|shao:少烧|she:社设舍|shen:身深神|" +
	"sheng:生声省|shi:是时事十|shou:手受收|shu:书数树输|shua:刷|" +
	"shuai:帅摔|shuang:双爽|shui:水谁睡|shun:顺|shuo:说|si:四死思|" +
	"song:送松|su:素速苏|suan:算酸|sui:虽随岁|sun:孙损|suo:所锁|" +
	"ta:他她它塔|tai:太台抬|tan:谈探碳|tang:唐糖躺|tao:套逃桃|" +
	"te:特|teng:疼腾|ti:体题提|tian:天田甜|tiao:条跳|tie:铁贴|" +
	"ting:听停挺|tong:同通痛|tou:头投偷|tu:图土突|tuan:团|" +
	"tui:退推腿|tuo:脱拖|wa:挖娃|wai:外歪|wan:完万玩晚|" +
	"wang:王往网忘|wei:为位未味|wen:问文温|wo:我握窝|wu:五无物屋|" +
	"xi:西喜系洗|xia:下夏吓|xian:先现线县|xiang:想向相香|" +
	"xiao:小笑校|xie:写些谢|xin:心新信|xing:行星型姓|xiong:兄熊|" +
	"xiu:修秀|xu:需许续|xuan:选宣|xue:学雪|xun:寻训|" +
	"ya:呀压牙|yan:眼烟严言|yang:样阳养|yao:要药摇|ye:也夜叶|" +
	"yi:一以已意|yin:因音银|ying:应英影|yong:用永拥|you:有又由友|" +
	"yu:与于语雨|yuan:元远院原|yue:月越约|yun:云运|" +
	"za:杂砸|zai:在再|zan:咱赞|zao:早造遭|ze:则责|zeng:增|" +
	"zha:炸扎|zhai:摘窄|zhan:站战占|zhang:张长章|zhao:找照招|" +
	"zhe:这着者|zhen:真针镇|zheng:正整争|zhi:只之知直|" +
	"zhong:中种重终|zhou:周州|zhu:住主注助|zhuan:转专|zhuang:装状|" +
	"zhui:追|zhun:准|zhuo:桌捉|zi:子自字|zong:总宗|zou:走|" +
	"zu:组足族|zui:最嘴罪|zun:尊|zuo:做作坐"

var (
	defaultTypoDataOnce sync.Once
	defaultTypoData     *TypoData
)

// DefaultTypoData 返回内置错别字数据（拼音表 + 派生字频）。
//
// 内置字频按同音组内顺序递减生成，仅用于保证无外部数据时功能可用；
// 生产环境应通过 LoadTypoData 读取 Python 版 depends-data/char_frequency.json。
func DefaultTypoData() *TypoData {
	defaultTypoDataOnce.Do(func() {
		pinyinDict := make(map[string][]string)
		charFreq := make(map[string]float64)
		for _, group := range strings.Split(builtinPinyinTable, "|") {
			if group == "" {
				continue
			}
			idx := strings.Index(group, ":")
			if idx < 0 {
				continue
			}
			py := group[:idx]
			chars := []rune(group[idx+1:])
			for i, ch := range chars {
				pinyinDict[py] = append(pinyinDict[py], string(ch))
				// 组内越靠前的字频率越高，最低 1，避免被 MinFreq 过滤。
				freq := float64(200 - i*10)
				if freq < 1 {
					freq = 1
				}
				if existing, ok := charFreq[string(ch)]; !ok || freq > existing {
					charFreq[string(ch)] = freq
				}
			}
		}
		defaultTypoData = &TypoData{
			PinyinDict:    pinyinDict,
			CharFrequency: charFreq,
			WordFrequency: map[string]float64{},
		}
	})
	return defaultTypoData
}

// LoadTypoData 从目录装载错别字语言数据。
//
// 读取文件（均可不存于）：
//   - char_frequency.json：{"字": 频率}
//   - pinyin_dict.json：{"拼音": ["字", ...]}
//   - word_frequency.json：{"词": 词频}
//
// 拼音表缺失时回退到内置表；字频缺失时按内置表生成。
func LoadTypoData(dir string) (*TypoData, error) {
	base := DefaultTypoData()
	data := &TypoData{
		PinyinDict:    cloneStringSliceMap(base.PinyinDict),
		CharFrequency: cloneFloatMap(base.CharFrequency),
		WordFrequency: map[string]float64{},
	}

	if dir == "" {
		return data, nil
	}
	if pinyinPath := filepath.Join(dir, "pinyin_dict.json"); fileExists(pinyinPath) {
		var loaded map[string][]string
		if err := readJSONFile(pinyinPath, &loaded); err != nil {
			return nil, fmt.Errorf("读取拼音表失败: %w", err)
		}
		if len(loaded) > 0 {
			data.PinyinDict = loaded
		}
	}
	if freqPath := filepath.Join(dir, "char_frequency.json"); fileExists(freqPath) {
		var loaded map[string]float64
		if err := readJSONFile(freqPath, &loaded); err != nil {
			return nil, fmt.Errorf("读取字频表失败: %w", err)
		}
		if len(loaded) > 0 {
			data.CharFrequency = loaded
		}
	}
	if wordPath := filepath.Join(dir, "word_frequency.json"); fileExists(wordPath) {
		var loaded map[string]float64
		if err := readJSONFile(wordPath, &loaded); err != nil {
			return nil, fmt.Errorf("读取词频表失败: %w", err)
		}
		data.WordFrequency = loaded
	}
	return data, nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func readJSONFile(path string, out any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func cloneStringSliceMap(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func cloneFloatMap(in map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
