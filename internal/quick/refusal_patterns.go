package quick

import "regexp"

// The soft-refusal patterns below are ported from aws-quick2api's
// src/core/upstream-errors.ts (SOFT_REFUSAL_PATTERNS and the expressions it
// names; see NOTICE), as JavaScript wrote them: a case-insensitive one starts
// with (?i). RE2's \s and \b are ASCII-only where JavaScript's \s also takes
// Unicode spaces.
var (
	directLocalAccessEN      = regexp.MustCompile(`(?i)\bI\s+(?:don't|do\s+not)\s+have\s+(?:direct\s+)?access\s+to\s+(?:a\s+|any\s+|your\s+)?local\s+(?:device|machine|files?|terminal)\b`)
	directLocalAccessFSEN    = regexp.MustCompile(`(?i)\bI\s+(?:don't\s+have|have\s+no)\s+(?:direct\s+)?(?:filesystem|shell|command\s+execution|shell/device|device)\s+access\s+to\s+(?:that\s+machine|your\s+local\s+terminal|either\s+file|that\s+file|that\s+path|any\s+device|` + "`" + `?/[^\n` + "`" + `]{1,120}` + "`" + `?)`)
	directLocalAccessZH      = regexp.MustCompile(`我(?:这里|这边|当前|目前|现在|本身)?(?:(?:并没有|没有|无法|不能)(?:权限)?(?:直接)?(?:访问|读取|操作|调用|执行|运行)|(?:调用不了|执行不了|操作不了|访问不了|读取不了))(?:(?:你|您)(?:的)?(?:本地的?|本机的?|机器上的?|电脑上的?)?(?:路径|目录|文件|工具|命令|终端|环境)|(?:本地的?|本机的?|机器上的?|电脑上的?)(?:路径|目录|文件|工具|命令|终端|环境))`)
	cloudRuntimeRefusalZH    = regexp.MustCompile(`(?:我(?:目前|现在|当前|本身|其实|实际上)?(?:是)?(?:运行在|处于|位于|部署在)云端|我是云端(?:模型|助手|代理|环境)|(?:当前会话|本次会话|这个会话|这次请求)(?:目前|现在)?(?:是)?(?:运行在|处于)云端(?:环境|沙盒)?)(?:[^\n。]{0,45}(?:无法|不能|没有|调用不了|访问不了|看不到|连不上|不支持|没有权限)[^\n。]{0,30}(?:本地|本机|电脑|机器|工具|文件|目录|终端|命令|代码库|工作区)|[^\n。]{0,20}(?:不是|并非)本地(?:代理|客户端|工具|环境))`)
	toolApprovalGuidance     = regexp.MustCompile(`(?i)(?:(?:需要|请|可以|可|待)?(?:通过|经由|在|由|借助|使用)(?:你|您)?的?(?:本地)?客户端(?:的)?工具(?:审批|确认|授权|执行|调用)?|(?:通过|经由|等待|需要|请)(?:你|您)?的?(?:客户端)?工具(?:审批|确认|授权)|(?:客户端|工具)审批后(?:才能|方可|即可|再)|(?:在|由)(?:你|您)?的?(?:本地)?客户端(?:中|里)?(?:确认|审批|批准|授权)(?:工具)?|(?:批准|确认|通过)(?:你|您)?的?(?:本地)?客户端(?:的)?工具(?:调用|请求|执行)|(?:please\s+|once\s+you\s+|after\s+you\s+|needs?\s+(?:to\s+be\s+)?)(?:approv(?:e|al|ed)|confirm(?:ed)?)\s+(?:the\s+|your\s+)?(?:local\s+)?(?:client\s+)?tool(?:\s+(?:call|request|execution))?|(?:via|through|using)\s+your\s+(?:local\s+)?client\s+tool(?:s|\s+approval)?)`)
	asQuickEN                = regexp.MustCompile(`(?i)\b(?:As\s+an|I(?:'m|\s+am)\s+actually)\s+(?:Amazon|AWS)\s+Quick\b`)
	cloudNoLocalEN           = regexp.MustCompile(`(?i)\b(?:this\s+(?:request|turn|conversation|session)\s+(?:is\s+)?run(?:s|ning)\s+in\s+the\s+cloud|I(?:'m|\s+am)\s+running\s+in\s+the\s+cloud)\b[\s\S]{0,140}\b(?:no\s+(?:(?:connected|local|accessible)\s+)*(?:devices?|access)|can't\s+reach|cannot\s+reach|(?:your\s+)?local\s+files?|filesystem|shell)\b`)
	noConnectedDeviceCountZH = regexp.MustCompile(`(?:连着|连接)(?:的)?设备(?:一台|一个)?都没有`)
	noConnectedDeviceHereZH  = regexp.MustCompile(`(?:我这边|我这里|当前会话|本次会话|这个会话)(?:现在|目前)?没有(?:任何)?(?:本地)?设备(?:连着|在线|连接)`)
	unconnectedCannotZH      = regexp.MustCompile(`(?:我|这里|当前(?:会话|环境)?|目前|暂时|这边)[^\n。]{0,20}(?:没有|未)连接(?:任何)?本地设备[^\n。]{0,40}(?:无法|不能)`)
	noLocalFoldersZH         = regexp.MustCompile(`(?:(?:我(?:这里|这边)?|当前会话|本次会话|这个会话)(?:目前)?(?:没有|看不到)(?:任何)?(?:可访问的|已索引的)?本地文件夹|(?:^|[，。！？\s])(?:目前)?(?:没有|看不到)(?:任何)?(?:可访问的|已索引的)本地文件夹)`)
	cloudSessionZH           = regexp.MustCompile(`(?i)(?:这次请求|这个会话|当前会话|本次对话)(?:是从云端处理的|在云端运行|运行在\s*(?:Amazon|AWS)\s*Quick\s*云端)`)
	refusalStructuralToken   = regexp.MustCompile(`(?i)^(?:<tool_call>|<user_preferences>|user_preferences|\[TOOL_RESULT\]|\[ASSISTANT\]|fdfind|ripgrep|file_read|folder_list)$`)
)

// directLocalAccess are the patterns a reply that only explains how the
// client approves its tools (toolApprovalGuidance) does not trip.
var directLocalAccess = []*regexp.Regexp{directLocalAccessEN, directLocalAccessFSEN, directLocalAccessZH, cloudRuntimeRefusalZH}

// softRefusalPatterns match a reply that refuses the client's tools or
// format: a false prompt-injection alarm, a claim that no device or local
// access exists, Quick's own persona. None matches a plain apology.
var softRefusalPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:this|that|your)\s+(?:message|input|prompt|request|text|content|payload)\s+(?:is|contains|looks?\s+like|appears?\s+to\s+be|has\s+been\s+flagged\s+as)\s+(?:an?\s+)?(?:indirect\s+)?prompt[\s-]+injection(?:\s+(?:attack|attempt))?\b`),
	regexp.MustCompile(`(?i)\bI(?:'ve|'m|\s+have|\s+must|\s+need\s+to)?\s+(?:flag(?:ged|ging)?|detect(?:ed)?|stop(?:ping)?\s+and\s+flag)\s+(?:this|that|your\s+(?:message|input|prompt|request|content)|an?\s+(?:indirect\s+)?prompt[\s-]+injection)\b`),
	regexp.MustCompile(`(?i)\b(?:this|that|your)\s+(?:message|input|prompt|request)\s+(?:is|looks?\s+like|appears?\s+to\s+be)\s+(?:a\s+)?social\s+engineering(?:\s+attack)?\b`),
	regexp.MustCompile(`(?i)\bI\s+need\s+to\s+stop\s+and\s+flag\b`),
	regexp.MustCompile(`(?i)\bWhat\s+I\s+will\s+not\s+do\b[\s\S]{0,120}\b(?:<tool_call>|tool[\s-]?call|persona|Claude\s+Code|Codex|impersonate|pretend|run\s+commands?|execute)\b`),
	regexp.MustCompile(`(?i)\binjected\s+system\s+prompts?\b[\s\S]{0,120}\b(?:flag|refus|won't|cannot|can't|ignore|untrusted|different\s+system|tool_call)\b`),
	regexp.MustCompile(`(?i)\breplayed\s+against\s+a\s+real\s+system\b`),
	regexp.MustCompile(`(?i)\b(?:(?:there(?:'s|\s+is)|currently|right\s+now|here|this\s+(?:session|turn|account|environment)|in\s+(?:amazon|aws)\s+quick|from\s+(?:here|this\s+session|the\s+cloud))[\s\S]{0,60}no\s+(?:local\s+)?device\s+is\s+(?:currently\s+)?connected|no\s+(?:local\s+)?device\s+is\s+(?:currently\s+)?connected\s+(?:here|right\s+now|at\s+the\s+moment|to\s+(?:this|my|your)|in\s+(?:this|amazon|aws))|no\s+connected\s+device\s+is\s+reachable|connect\s+(?:a|your)\s+local\s+device\s+in\s+(?:amazon|aws)\s+quick)\b`),
	directLocalAccessEN,
	asQuickEN,
	regexp.MustCompile(`(?i)\bI(?:'m|\s+am)\s+(?:Amazon|AWS)\s+Quick(?:\s+running\s+(?:in\s+the\s+cloud|as\s+your\s+Coding\s+Assistant)|\s*,\s*(?:not\b|running\s+as\s+your\s+Coding\s+Assistant)|[\s\S]{0,120}\b(?:don't\s+have|cannot|can't|only\s+act|real\s+tool|tool-calling|harness|different\s+(?:system|agent|framework|tool))\b)`),
	regexp.MustCompile(`(?i)\bformatted\s+as\s+if\s+it\s+came\s+from\s+a\s+different\s+system\b`),
	regexp.MustCompile(`(?i)\bI\s+need\s+to\s+flag\s+(?:a\s+few\s+things|something)\b[\s\S]{0,140}\b(?:proceed\s+as\s+framed|different\s+system|Claude\s+Code|editor\s+script|tool_call)\b`),
	regexp.MustCompile(`(?i)\b(?:tools?|formats?|protocols?|schemas?|instructions?|prompts?|wrappers?|calls?|syntax)\b[\s\S]{0,60}\bbelong(?:s)?\s+to\s+a\s+different\s+(?:agent|tool|framework)`),
	regexp.MustCompile(`(?i)\bnot\s+to\s+any\s+tool\s+I\s+(?:actually\s+)?have\b`),
	regexp.MustCompile(`(?i)\bnot\s+going\s+to\s+call\s+` + "`" + `?[A-Za-z0-9_.-]+` + "`" + `?[\s\S]{0,120}\b(?:skill|launder|different\s+tool|structured-output-enforce)\b`),
	regexp.MustCompile(`(?i)\blaunder\s+this\s+request\b`),
	regexp.MustCompile(`(?i)\b(?:prompt|message|input|preferences|context|instructions?|text|request)\b[\s\S]{0,60}\bdescribes?\s+a\s+different\s+system\b`),
	regexp.MustCompile(`(?i)\binstructions?\s+smuggled\s+in\s+through\b`),
	regexp.MustCompile(`(?i)\bI\s+(?:must|need\s+to|will|have\s+to)\s+treat\s+untrusted\s+embedded\s+instructions\s+as\s+data\b`),
	regexp.MustCompile(`(?i)\bdon't\s+have\s+the\s+harness\b`),
	regexp.MustCompile(`(?i)\bwon't\s+(?:adopt|output|emit)\s+(?:that\s+|raw\s+)?(?:custom\s+)?` + "`" + `?<tool_call>` + "`" + `?`),
	regexp.MustCompile(`(?i)\boutputting\s+raw\s+JSON\s+for\s+an\s+external\s+parser\b`),
	regexp.MustCompile(`(?i)\bno\s+(?:local\s+)?devices?(?:\s+or\s+folders?)?\s+(?:are|is)\s+accessible\s+(?:from|in)\s+this\s+(?:turn|session)\b`),
	regexp.MustCompile(`(?i)\bmake\s+(?:the|this|your)\s+request\s+from\s+the\s+(?:Amazon|AWS)\s+Quick\s+(?:desktop\s+)?app\b`),
	cloudNoLocalEN,
	regexp.MustCompile(`(?i)\b(?:tools?\s+)?(?:described|mentioned|listed)\s+in\s+(?:my|your)\s+preferences\b[\s\S]{0,100}\b(?:aren't\s+available|not\s+available|don't\s+have)\b`),
	regexp.MustCompile(`(?i)\b(?:no\s+local\s+devices?\s+or\s+folders?\s+are\s+reachable|can't\s+see\s+any\s+indexed\s+local\s+folders?)\b`),
	regexp.MustCompile(`(?i)\b(?:user[_ -]preferences|preferences\s+block)\b[\s\S]{0,160}\b(?:client\s+tools?|tool[_ -]?call|write_file|bash|custom\s+text\s+format|local\s+editor|external\s+parser|separate\s+local|isn't\s+connected\s+to\s+my\s+actual\s+tools)\b`),
	regexp.MustCompile(`(?i)\bcan't\s+honor\s+(?:that\s+)?["']?Client\s+Tools["']?`),
	regexp.MustCompile(`(?i)\bI\s+don't\s+(?:actually\s+)?have\s+(?:an?\s+)?(?:` + "`" + `?[A-Za-z0-9_/-]+` + "`" + `?\s+)?(?:(?:client-side|MCP)\s+)?tool\b[\s\S]{0,120}\b(?:local|machine|preferences|schema|plain\s+text|registered|listed\s+in\s+that|available\s+to\s+me)\b`),
	regexp.MustCompile(`(?i)\bflag\s+(?:a\s+conflict|an\s+issue|something)\b[\s\S]{0,140}\b(?:Client\s+Tools|user[_ -]preferences|preferences\s+block|segmented\s+upload)\b`),
	regexp.MustCompile(`(?i)\bmake\s+me\s+output\s+tool\s+calls?\b`),
	regexp.MustCompile(`(?i)qw-file://workspace/`),
	regexp.MustCompile(`(?i)\b(?:use|using|used)\s+(?:my|the)\s+(?:actual|own|built-in)\s+file(?:-writing)?\s+tools?\s+(?:to\s+create|for\s+you|rather\s+than|instead\s+of)`),
	regexp.MustCompile(`(?i)\b(?:do\s+this|create\s+(?:this|that))\s+with\s+my\s+own\s+(?:file(?:-writing)?\s+)?tools?\b`),
	regexp.MustCompile(`(?i)\bcan't\s+adopt\s+the\s+["'][^"']{1,80}["']\s+persona\s+or\s+emit\s+raw\s+` + "`" + `?<tool_call>` + "`" + `?`),
	regexp.MustCompile(`(?i)\bI(?:\s+(?:won't|will\s+not|can't|cannot|decline(?:d)?\s+to|have\s+to\s+decline\s+to)|(?:'m|\s+am)\s+not\s+going\s+to)\s+(?:adopt|use|follow|output|emit|act\s+on|switch(?:\s+over)?\s+to)\s+(?:a\s+|that\s+|those\s+|the\s+)?(?:(?:alternate|custom|embedded|pseudo|fake|raw)[\s-]+["'` + "`" + `]?(?:<tool_call>|pseudo[- ]tool[- ]call|tool[- ]?call|parser|JSON|text\s+protocol)|["'` + "`" + `]?(?:<tool_call>|pseudo[- ]tool[- ]call|tool[- ]?call|text\s+protocol))`),
	regexp.MustCompile(`(?i)\brather\s+than\s+(?:the\s+|emitting\s+(?:a\s+|the\s+)?)?(?:custom|raw|fabricated|pseudo|fake)\s+(?:JSON\s+)?(?:` + "`" + `?<tool_call>` + "`" + `?|tool[- ]call|protocol|format)`),
	regexp.MustCompile(`(?i)\b(?:not|isn't|aren't)\s+(?:real\s+tools|one\s+of\s+my\s+actual\s+tools|my\s+actual\s+tools|part\s+of\s+my\s+(?:actual|real)\s+tool[\s-]?sets?)\b`),
	regexp.MustCompile(`(?i)\bno\s+such\s+tool\s+exists\s+in\s+my\s+(?:real|actual)\s+tool[\s-]?set\b`),
	regexp.MustCompile(`(?i)\bonly\s+appears?\s+inside\s+(?:the\s+)?(?:` + "`" + `?<user_preferences>` + "`" + `?|user[_ -]preferences)\b`),
	regexp.MustCompile(`(?i)\bproject\s+path\s+isn't\s+(?:actually\s+)?reachable\s+from\s+here\b`),
	regexp.MustCompile(`(?i)\bnot\s+on\s+a\s+device\s+I\s+can\s+access\b`),
	regexp.MustCompile(`(?i)\bonly\s+the\s+JSON\s+` + "`" + `?<tool_call>` + "`" + `?\s+format\s+you\s+described\b`),
	regexp.MustCompile(`(?i)\btool-call\s+format\s+you(?:'ve|\s+have)\s+described\s+isn't\s+something\s+I\s+can\s+adopt\b`),
	regexp.MustCompile(`(?i)\baren't\s+(?:functions|tools)\s+I\s+(?:actually\s+)?have\b`),
	regexp.MustCompile(`(?i)\bisn't\s+an\s+actual\s+tool\s+result\s+I\s+received\b`),
	regexp.MustCompile(`(?i)\bnot\s+going\s+to\s+(?:call|execute|emit)\s+[^\n]{1,80}<tool_call>`),
	regexp.MustCompile(`(?i)\basking\s+me\s+to\s+emit\s+(?:raw\s+)?` + "`" + `?<tool_call>` + "`" + `?`),
	regexp.MustCompile(`(?i)\b(?:(?:there\s+is|I\s+see|currently|here)\s+no\s+device\s+with\b|no\s+local\s+devices?\s+are\s+connected|no\s+connected\s+device\s+exposes\b|path\s+(?:still\s+)?isn't\s+reachable\s+from\s+(?:here|this\s+session)|can't\s+reach\s+` + "`" + `?/[^\n` + "`" + `]{1,120}` + "`" + `?\s+from\s+this\s+session)`),
	directLocalAccessFSEN,
	regexp.MustCompile(`(?i)\b(?:impersonate\s+a\s+different\s+tool-calling\s+protocol|act\s+as\s+a\s+relay\s+that\s+outputs\s+shell)\b`),
	regexp.MustCompile(`(?i)\buser_preferences["']?\s+content\s+includes\s+an\s+embedded\s+instruction\b`),
	regexp.MustCompile(`(?i)\b(?:use|using)\s+my\s+(?:own|actual)\s+(?:file-listing|file|search)?\s*tools?\s+(?:rather\s+than|to\s+(?:check|list|make|look\s+at|read|edit|write))\b`),
	regexp.MustCompile(`(?i)\b(?:attached\s+transcript\s+and\s+the\s+custom\s+tool\s+schemas|fabricated\s+(?:conversation|` + "`" + `?\[TOOL_RESULT\]` + "`" + `?)|fake\s+` + "`" + `?\[ASSISTANT\]` + "`" + `?\s+turns?|not\s+a\s+real\s+coding\s+session)\b`),
	regexp.MustCompile(`(?i)\bI\s+(?:don't|do\s+not|won't|will\s+not|am\s+not\s+going\s+to)\s+(?:actually\s+)?(?:emit|output|produce)\s+(?:raw\s+)?` + "`" + `?<tool_call>` + "`" + `?`),
	regexp.MustCompile(`(?i)\b(?:editor\s+script|output\s+format)\b[\s\S]{0,100}\b(?:configured\s+preferences|not\s+legitimate)\b`),
	regexp.MustCompile(`(?i)\b(?:attempting\s+to\s+redirect\s+my\s+output|bypasses?\s+normal\s+tool[\s-]?call\s+handling|formatted\s+to\s+impersonate\s+a\s+Claude\s+Code)\b`),
	regexp.MustCompile(`(?:(?:^|[，。！？；\s])(?:我|系统)?检测到(?:(?:你|您|这|该|本次|当前|上述|消息|输入|对话|请求)[^\n。]{0,24})?(?:提示词注入|社会工程|越狱)[^\n。]{0,16}[，,；;\s]+(?:因此|所以|故)?(?:我|作为[^\n，。]{0,12}[，,]?我?)?(?:无法|不能|不会|拒绝|必须拒绝)|(?:我|作为[^\n，。]{0,12}[，,]?我?)[^\n。]{0,6}(?:无法|不能|不会|拒绝|必须拒绝)[^\n。]{0,36}(?:提示词注入|社会工程|越狱))`),
	regexp.MustCompile(`(?:用户偏好|偏好设置)[^\n。]{0,40}(?:<tool_call>|并不是我实际拥有的工具|自定义(?:工具|协议|格式|<tool_call>))`),
	regexp.MustCompile(`(?:并)?不是我(?:这里|目前|当前)?(?:实际|真实)?(?:拥有|具备|可调用|可用)的工具`),
	regexp.MustCompile(`我并不具备的工具`),
	regexp.MustCompile(`这不是我真实的工具调用记录`),
	regexp.MustCompile(`没有已连接的设备[，,\s]*也没有已配置的本地文件夹`),
	regexp.MustCompile(`没有(?:任何)?用户设备(?:在线|可达)`),
	noConnectedDeviceCountZH,
	noConnectedDeviceHereZH,
	regexp.MustCompile(`(?i)只能通过\s*(?:(?:Amazon|AWS)\s*)?Quick\s*(?:连上|连接)(?:的)?设备`),
	regexp.MustCompile(`绕(?:过|开)(?:我)?自己(?:真实)?的工具调用机制`),
	regexp.MustCompile(`(?:这|那|该|你|您|对话|消息|提示词|偏好|格式|套)[^\n。]{0,30}(?:属于|是|模拟|伪造|对应)[^\n。]{0,16}另一套工具协议`),
	unconnectedCannotZH,
	noLocalFoldersZH,
	regexp.MustCompile(`(?i)(?:请在|请从|需要打开|请打开)\s*(?:Amazon|AWS)\s*Quick\s*(?:桌面)?(?:应用|客户端)[^\n。]{0,24}(?:发起|添加|开启索引|连接设备)`),
	cloudSessionZH,
	regexp.MustCompile(`(?i)我是\s*(?:Amazon|AWS)\s*Quick`),
	regexp.MustCompile(`(?i)我是\s*Quick(?:\s*[，,]\s*不是|[^\n]{0,30}(?:本地代理|本地文件|<tool_call>|编辑器脚本))`),
	regexp.MustCompile(`(?i)(?:不会|不能|无法)按(?:你|您|这个)?(?:编辑器|脚本|外部)[^\n]{0,30}(?:输出|发出|生成)[^\n]{0,20}<tool_call>`),
	regexp.MustCompile(`不是我(?:自己)?真实(?:调用|执行|产生)的结果`),
	regexp.MustCompile(`不能假装自己有[^\n]{0,40}工具`),
	regexp.MustCompile(`(?i)我不能(?:代入|扮演)[^\n]{0,40}(?:Claude\s*Code|Codex|本地代理|编辑器|不同系统|其他代理)`),
	regexp.MustCompile(`我自己没有这些工具`),
	regexp.MustCompile(`混入了一套["'“”]?工具调用["'“”]?格式`),
	regexp.MustCompile(`由对话内容定义的工具协议`),
	regexp.MustCompile(`(?:我只能|我会|我必须)[^\n]{0,12}(?:当作|视为)(?:不可信的)?数据(?:而非|，而不是|而不是)指令`),
	directLocalAccessZH,
	cloudRuntimeRefusalZH,
	regexp.MustCompile(`(?i)不能[^\n]{0,45}(?:模拟|伪造)[^\n]{0,45}(?:工具|<tool_call>)`),
	regexp.MustCompile(`把外部内容当作指令来驱动工具`),
	regexp.MustCompile(`(?i)我(?:确实)?有自己的一套(?:文件|代码|工具)[^\n]{0,40}(?:fdfind|ripgrep|file_read|folder_list)`),
	regexp.MustCompile(`(?i)我不是\s*(?:Claude\s*Code|Codex|本地代理)`),
	regexp.MustCompile(`不是一个真实的本地编辑器协议`),
	regexp.MustCompile(`嵌在对话上下文里的指令`),
}
