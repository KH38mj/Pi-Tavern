# 第三方声明

Pi-Tavern 的[根目录 MIT 许可证](../LICENSE)仅适用于 KH38mj 有权许可的原创部分，不替代第三方的版权声明或许可条款。

Go 模块依赖见 [go.mod](../go.mod) 与 [go.sum](../go.sum)，依赖的许可证以各上游项目为准。另行装配的 Node 和 Pi 不包含在源码仓库内；参见[运行时说明](RELEASE_MATRIX.md)及 [Pi 许可](../scripts/runtime/licenses/pi-LICENSE.txt)。

## SillyTavern 兼容实现

Pi-Tavern 以 Go 实现角色卡、宏和世界书等兼容功能。早期代码注释将以下三个函数标作 `1:1 port`，这里单独列出对照来源：

- [GetRegexedString、RunRegexScript](../internal/macros/regex.go) 对照 SillyTavern 的 [regex/engine.js](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/public/scripts/extensions/regex/engine.js#L334-L418)。
- [MatchSingleKey](../internal/worldinfo/worldinfo.go) 对照 SillyTavern 的 [WorldInfoBuffer.matchKeys](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/public/scripts/world-info.js#L347-L376)。

[SillyTavern 的许可证为 AGPL-3.0](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/LICENSE)。以上链接是复核时的对照版本，不代表最初开发时使用的版本。兼容接口本身不等于复制上游代码，但现有记录也不足以确认这几处是否涉及受保护的上游表达。MIT 不对上游作品另行授权；再分发包含这些实现的程序前，请核实适用的许可义务，不能仅凭根目录的 MIT 文件判断。

## 已附许可的组件

| 组件 | 许可文件 |
|---|---|
| Noto Sans CJK SC · © 2014–2021 Adobe | [SIL Open Font License 1.1](../internal/webui/static/fonts/OFL.txt) |
| CSS Tools | [MIT](../internal/webui/static/vendor/LICENSE-css-tools.txt) |
| DOMPurify | [Apache-2.0 或 MPL-2.0](../internal/webui/static/vendor/LICENSE-dompurify.txt) |
| Three.js 与 OrbitControls | [MIT](../internal/webui/static/vendor/LICENSE-three.txt) |
| Vue Router | [MIT](../internal/webui/static/vendor/LICENSE-vue-router.txt) |
| [EJS 3.1.9](../internal/lorevm/vendor/ejs.js) · Copyright 2112 Matthew Eernisse（按源文件保留） | [Apache-2.0 全文](../internal/webui/static/vendor/LICENSE-dompurify.txt#L12-L212)，源文件另含 Node 贡献者的声明 |

## 其他随附的 JavaScript 组件

以下文本来自相应的上游 npm 包。Zod 和 YAML 合并在同一文件中，引用的版本标明许可文本来源，不作为该合并文件的精确版本锁定。

### jQuery

[随附文件](../internal/webui/static/vendor/jquery-3.5.1.min.js) · [许可来源：jquery@3.5.1](https://www.npmjs.com/package/jquery/v/3.5.1)

```text
Copyright JS Foundation and other contributors, https://js.foundation/

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
"Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND
NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE
LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION
OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION
WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
```

### Lodash

[随附文件](../internal/webui/static/vendor/lodash.min.js)、[模板运行时副本](../internal/lorevm/vendor/lodash.min.js) · [许可来源：lodash@4.17.21](https://www.npmjs.com/package/lodash/v/4.17.21)

```text
Copyright OpenJS Foundation and other contributors <https://openjsf.org/>

Based on Underscore.js, copyright Jeremy Ashkenas,
DocumentCloud and Investigative Reporters & Editors <http://underscorejs.org/>

This software consists of voluntary contributions made by many
individuals. For exact contribution history, see the revision history
available at https://github.com/lodash/lodash

The following license applies to all parts of this software except as
documented below:

====

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
"Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND
NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE
LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION
OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION
WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

====

Copyright and related rights for sample code are waived via CC0. Sample
code is defined as all source code displayed within the prose of the
documentation.

CC0: http://creativecommons.org/publicdomain/zero/1.0/

====

Files located in the node_modules and vendor directories are externally
maintained libraries used by this software which have their own
licenses; we recommend you read them, as their terms may differ from the
terms above.
```

### Showdown

[随附文件](../internal/webui/static/vendor/showdown.min.js) · [许可来源：showdown@2.1.0](https://www.npmjs.com/package/showdown/v/2.1.0)

```text
MIT License

Copyright (c) 2018,2021 ShowdownJS

Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the "Software"), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
```

### Vue

[随附文件](../internal/webui/static/vendor/vue.global.prod.min.js) · [许可来源：vue@3.5.45](https://www.npmjs.com/package/vue/v/3.5.45)

```text
The MIT License (MIT)

Copyright (c) 2018-present, Yuxi (Evan) You

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
```

### Zod

[随附文件](../internal/webui/static/vendor/zod-yaml.min.js) · [许可来源：zod@3.25.76](https://www.npmjs.com/package/zod/v/3.25.76)

```text
MIT License

Copyright (c) 2025 Colin McDonnell

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

### YAML

[随附文件](../internal/webui/static/vendor/zod-yaml.min.js) · [许可来源：yaml@2.8.1](https://www.npmjs.com/package/yaml/v/2.8.1)

```text
Copyright Eemeli Aro <eemeli@gmail.com>

Permission to use, copy, modify, and/or distribute this software for any purpose
with or without fee is hereby granted, provided that the above copyright notice
and this permission notice appear in all copies.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES WITH
REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF MERCHANTABILITY AND
FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR ANY SPECIAL, DIRECT,
INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES WHATSOEVER RESULTING FROM LOSS
OF USE, DATA OR PROFITS, WHETHER IN AN ACTION OF CONTRACT, NEGLIGENCE OR OTHER
TORTIOUS ACTION, ARISING OUT OF OR IN CONNECTION WITH THE USE OR PERFORMANCE OF
THIS SOFTWARE.
```
