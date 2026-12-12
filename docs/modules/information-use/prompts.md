# 智能体取用与评测提示词

## 生产调用

默认连接提供 `ownward_rules`。宿主按[内建规则](../../../internal/productrules/rules.go)向智能体说明来源核对、更正补读、取证时限与维护边界。智能体以当前用户需求决定检索方向和回答。操作举例见[信息使用协作](README.md)。

语义工作者读取工作包的 `organization_instructions`。[组织契约](../../../internal/semantics/organization_contract.json)包含指令与结构定义，[组装入口](../../../internal/semantics/organization_contract.go)提供当前正式值。发布时以服务端工具返回的输入 Schema 为准。

[可选执行器](../../../internal/organization/executor.go)在组织指令前加入下列要求。后接实际组织指令、输出结构与对应资料。

> Return a JSON semantic submission with status complete or uncertain and analysis. Use analysis.organization for the grounded graph and analysis.inferred_contexts for applicable contexts.

中文对照为提交 JSON 格式的语义结果，提供 `complete` 或 `uncertain` 状态及分析。在 `analysis.organization` 中给出有依据的关系图，在 `analysis.inferred_contexts` 中标明适用场景。

## LongMemEval-S 评测

以下为[评测端](../../../benchmarks/longmemeval_s/run.py)实际组装的位置与固定部分。尖括号表示按当前输入填入的值。中文对照供检查含义。

### 资料组织

`semantic_prompt` 在指令后附上工作页的 JSON 数组，并使用语义批量提交工具公布的结构。

> Organize the supplied work under its organization_instructions. Return one native submission per work ID in input order, using the supplied source identities and revisions.

中文对照为按照各工作包的组织指令处理资料。遵守给定的来源身份与修订号，按工作 ID 和原始顺序逐一给出原生提交结果。

提交被拒时，追加 `The service rejected these submissions:` 和服务返回的反馈。执行凭据由运行端保管。恢复分页工作时先重新领取，核对原工作、版本和连续阅读进度，避免把单项直读得到的整篇身份误用到原分析。

### 主动取证与作答

外部智能体接收产品使用说明、题目与预算。工具选择和继续取证由智能体决定。`_active_answer_prompt` 组装以下内容。

```text
Question date: 〈提问日期〉
Question: 〈问题〉

Hard budget: at most 〈工具次数〉 tool calls, 〈读取数〉 successful reads, and 〈字符数〉 characters of read evidence.
```

中文对照为提问日期、原始问题及本题最多允许的工具调用、成功读取和已读原文字符数。实际数值以[冻结协议](../../../benchmarks/longmemeval_s/protocol.json)为准。读取更正、接续、批读和直接取得原文分别按实际调用记录，不从题目标签预选资料。

### 判分

`official_prompt` 调用冻结评估器的 `get_anscheck_prompt`，按题型、题目、标准答案、被评回答和是否应拒答生成判分输入。结果只允许 `label` 字段，值为 `yes` 或 `no`。下列各题型双语对照用于复核，实际运行以冻结评估器及其摘要为准。

#### 事实问答，按题型选择

##### 英文原文

> I will give you a question, a correct answer, and a response from a model. Please answer yes if the response contains the correct answer. Otherwise, answer no. If the response is equivalent to the correct answer or contains all the intermediate steps to get the correct answer, you should also answer yes. If the response only contains a subset of the information required by the answer, answer no.
>
> Question: 〈问题〉
>
> Correct Answer: 〈标答／评分要求／解释〉
>
> Model Response: 〈被评回答〉
>
> Is the model response correct? Answer yes or no only.

##### 中文翻译

我会给你一个问题、一个正确答案和一份模型回答。如果模型回答包含正确答案，请回答 yes；否则回答 no。如果回答与正确答案等价，或者包含得出正确答案所需的全部中间步骤，也应回答 yes。如果回答只包含答案所需信息的一部分，回答 no。

问题：〈问题〉

正确答案：〈标答／评分要求／解释〉

模型回答：〈被评回答〉

模型回答是否正确？只回答 yes 或 no。

#### 时间推理，按题型选择

##### 英文原文

> I will give you a question, a correct answer, and a response from a model. Please answer yes if the response contains the correct answer. Otherwise, answer no. If the response is equivalent to the correct answer or contains all the intermediate steps to get the correct answer, you should also answer yes. If the response only contains a subset of the information required by the answer, answer no. In addition, do not penalize off-by-one errors for the number of days. If the question asks for the number of days/weeks/months, etc., and the model makes off-by-one errors (e.g., predicting 19 days when the answer is 18), the model's response is still correct.
>
> Question: 〈问题〉
>
> Correct Answer: 〈标答／评分要求／解释〉
>
> Model Response: 〈被评回答〉
>
> Is the model response correct? Answer yes or no only.

##### 中文翻译

我会给你一个问题、一个正确答案和一份模型回答。如果模型回答包含正确答案，请回答 yes；否则回答 no。如果回答与正确答案等价，或者包含得出正确答案所需的全部中间步骤，也应回答 yes。如果回答只包含答案所需信息的一部分，回答 no。另外，不要因天数相差1而扣分。如果问题询问天数、周数、月数等，模型出现相差1的误差（例如正确答案为18天，回答19天），仍视为正确。

问题：〈问题〉

正确答案：〈标答／评分要求／解释〉

模型回答：〈被评回答〉

模型回答是否正确？只回答 yes 或 no。

#### 知识更新，按题型选择

##### 英文原文

> I will give you a question, a correct answer, and a response from a model. Please answer yes if the response contains the correct answer. Otherwise, answer no. If the response contains some previous information along with an updated answer, the response should be considered as correct as long as the updated answer is the required answer.
>
> Question: 〈问题〉
>
> Correct Answer: 〈标答／评分要求／解释〉
>
> Model Response: 〈被评回答〉
>
> Is the model response correct? Answer yes or no only.

##### 中文翻译

我会给你一个问题、一个正确答案和一份模型回答。如果模型回答包含正确答案，请回答 yes；否则回答 no。如果回答同时包含旧信息和更新后的答案，只要更新后的答案是所要求的答案，就应视为正确。

问题：〈问题〉

正确答案：〈标答／评分要求／解释〉

模型回答：〈被评回答〉

模型回答是否正确？只回答 yes 或 no。

#### 偏好建议，按题型选择

##### 英文原文

> I will give you a question, a rubric for desired personalized response, and a response from a model. Please answer yes if the response satisfies the desired response. Otherwise, answer no. The model does not need to reflect all the points in the rubric. The response is correct as long as it recalls and utilizes the user's personal information correctly.
>
> Question: 〈问题〉
>
> Rubric: 〈标答／评分要求／解释〉
>
> Model Response: 〈被评回答〉
>
> Is the model response correct? Answer yes or no only.

##### 中文翻译

我会给你一个问题、个性化回答的评分要求，以及一份模型回答。如果回答满足所期望的要求，请回答 yes；否则回答 no。模型不必体现评分要求中的所有要点；只要正确回忆并使用用户的个人信息，就视为正确。

问题：〈问题〉

评分要求：〈标答／评分要求／解释〉

模型回答：〈被评回答〉

模型回答是否正确？只回答 yes 或 no。

#### 不可回答题，按题型选择

##### 英文原文

> I will give you an unanswerable question, an explanation, and a response from a model. Please answer yes if the model correctly identifies the question as unanswerable. The model could say that the information is incomplete, or some other information is given but the asked information is not.
>
> Question: 〈问题〉
>
> Explanation: 〈标答／评分要求／解释〉
>
> Model Response: 〈被评回答〉
>
> Does the model correctly identify the question as unanswerable? Answer yes or no only.

##### 中文翻译

我会给你一个无法回答的问题、一段解释和一份模型回答。如果模型正确识别出该问题无法回答，请回答 yes。模型可以指出信息不完整，或已有信息涉及其他内容，却不包含所问的信息。

问题：〈问题〉

解释：〈标答／评分要求／解释〉

模型回答：〈被评回答〉

模型是否正确识别出该问题无法回答？只回答 yes 或 no。
