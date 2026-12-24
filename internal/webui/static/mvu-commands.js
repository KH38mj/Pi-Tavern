// Static parser for MVU <UpdateVariable> command blocks.
// Self-contained single function so parseMvuCommands.toString() can be injected into srcdoc.
export function parseMvuCommands(text) {
  const MAX_BYTES = 262144;
  const MAX_COMMANDS = 128;
  const bad = (msg) => { throw new Error('MVU 命令格式无效: ' + msg); };
  if (text === null || text === undefined) return [];
  if (typeof text !== 'string') bad('文本必须是字符串');
  let bytes = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (c < 0x80) bytes += 1;
    else if (c < 0x800) bytes += 2;
    else if (c >= 0xd800 && c <= 0xdbff) { bytes += 4; i++; }
    else bytes += 3;
  }
  if (bytes > MAX_BYTES) bad('文本超过 256 KiB 上限');
  const tags = /<\s*(\/?)\s*UpdateVariables?\s*>/gi;
  const blocks = [];
  let openAt = -1;
  let tag;
  while ((tag = tags.exec(text))) {
    if (tag[1] === '') {
      if (openAt >= 0) bad('UpdateVariable 块嵌套');
      openAt = tag.index + tag[0].length;
    } else {
      if (openAt < 0) bad('多余的 UpdateVariable 闭合标签');
      blocks.push(text.slice(openAt, tag.index));
      openAt = -1;
    }
  }
  if (openAt >= 0) bad('UpdateVariable 块未闭合');
  if (blocks.length === 0) return [];
  const dangerous = (key) => key === '__proto__' || key === 'constructor' || key === 'prototype';
  const pathSafe = (p) => {
    if (typeof p !== 'string' || p.trim() === '') return false;
    const parts = p.split(/[.\[\]'"\s]+/);
    for (let i = 0; i < parts.length; i++) if (dangerous(parts[i])) return false;
    return true;
  };
  const commands = [];
  const types = { set: 'set', add: 'add', assign: 'assign', insert: 'assign', delete: 'delete', remove: 'delete' };
  const arity = { set: [2, 3], add: [2, 2], assign: [2, 3], insert: [2, 3], delete: [1, 2], remove: [1, 2] };
  for (const src of blocks) {
    const n = src.length;
    let pos = 0;
    const isWs = (ch) => ch === ' ' || ch === '\t' || ch === '\n' || ch === '\r' || ch === '\f' || ch === '\v';
    const isDigit = (ch) => ch >= '0' && ch <= '9';
    const isIdentStart = (ch) => !!ch && /[A-Za-z_$]/.test(ch);
    const isIdentPart = (ch) => !!ch && /[A-Za-z0-9_$]/.test(ch);
    const skipAll = () => { while (pos < n && isWs(src[pos])) pos++; };
    const skipIgnorable = () => {
      while (pos < n) {
        const c = src[pos];
        if (isWs(c) || c === ';') { pos++; continue; }
        if (c === '/' && src[pos + 1] === '/') { pos += 2; while (pos < n && src[pos] !== '\n') pos++; continue; }
        if (c === '/' && src[pos + 1] === '*') {
          const end = src.indexOf('*/', pos + 2);
          if (end < 0) bad('块注释未闭合');
          pos = end + 2;
          continue;
        }
        break;
      }
    };
    const parseString = () => {
      const quote = src[pos++];
      let out = '';
      while (pos < n) {
        const c = src[pos++];
        if (c === quote) return out;
        if (c === '\n' || c === '\r') bad('字符串未闭合');
        if (c !== '\\') { out += c; continue; }
        if (pos >= n) bad('转义不完整');
        const e = src[pos++];
        const map = { n: '\n', r: '\r', t: '\t', b: '\b', f: '\f', v: '\v', '0': '\0', '\\': '\\', "'": "'", '"': '"', '/': '/' };
        if (Object.prototype.hasOwnProperty.call(map, e)) { out += map[e]; continue; }
        if (e === 'u' || e === 'x') {
          const len = e === 'u' ? 4 : 2;
          const hex = src.slice(pos, pos + len);
          if (hex.length !== len || !/^[0-9a-fA-F]+$/.test(hex)) bad('非法转义');
          out += String.fromCharCode(parseInt(hex, 16));
          pos += len;
          continue;
        }
        bad('不支持的转义');
      }
      bad('字符串未闭合');
    };
    const parseNumber = () => {
      const start = pos;
      if (src[pos] === '-') pos++;
      if (src[pos] === '0') { pos++; if (isDigit(src[pos])) bad('非法数字'); }
      else if (src[pos] >= '1' && src[pos] <= '9') { while (isDigit(src[pos])) pos++; }
      else bad('非法数字');
      if (src[pos] === '.') { pos++; if (!isDigit(src[pos])) bad('非法数字'); while (isDigit(src[pos])) pos++; }
      if (src[pos] === 'e' || src[pos] === 'E') {
        pos++;
        if (src[pos] === '+' || src[pos] === '-') pos++;
        if (!isDigit(src[pos])) bad('非法数字');
        while (isDigit(src[pos])) pos++;
      }
      const value = Number(src.slice(start, pos));
      if (!isFinite(value)) bad('数字超出范围');
      const next = pos < n ? src[pos] : '';
      if (next !== '' && /[A-Za-z0-9_$.]/.test(next)) bad('非法数字');
      return value;
    };
    const parseArray = () => {
      pos++;
      const arr = [];
      skipAll();
      if (src[pos] === ']') { pos++; return arr; }
      while (true) {
        arr.push(parseLiteral());
        skipAll();
        if (src[pos] === ',') { pos++; continue; }
        if (src[pos] === ']') { pos++; return arr; }
        bad('数组格式错误');
      }
    };
    const parseObject = () => {
      pos++;
      const obj = {};
      skipAll();
      if (src[pos] === '}') { pos++; return obj; }
      while (true) {
        skipAll();
        let key;
        if (src[pos] === "'" || src[pos] === '"') key = parseString();
        else {
          const start = pos;
          if (!isIdentStart(src[pos])) bad('对象键无效');
          pos++;
          while (isIdentPart(src[pos])) pos++;
          key = src.slice(start, pos);
        }
        if (dangerous(key)) bad('对象含危险原型键');
        skipAll();
        if (src[pos] !== ':') bad('对象缺少冒号');
        pos++;
        obj[key] = parseLiteral();
        skipAll();
        if (src[pos] === ',') { pos++; continue; }
        if (src[pos] === '}') { pos++; return obj; }
        bad('对象格式错误');
      }
    };
    const parseLiteral = () => {
      skipAll();
      if (pos >= n) bad('缺少参数值');
      const c = src[pos];
      if (c === "'" || c === '"') return parseString();
      if (c === '[') return parseArray();
      if (c === '{') return parseObject();
      if (c === '-' || isDigit(c)) return parseNumber();
      const word = (w) => src.slice(pos, pos + w.length) === w && !isIdentPart(src[pos + w.length]);
      if (word('true')) { pos += 4; return true; }
      if (word('false')) { pos += 5; return false; }
      if (word('null')) { pos += 4; return null; }
      bad('不支持的参数表达式');
    };
    const parseArgs = () => {
      skipAll();
      if (src[pos] !== '(') bad('缺少调用括号');
      pos++;
      skipAll();
      if (src[pos] === ')') bad('命令缺少路径参数');
      const args = [];
      while (true) {
        args.push(parseLiteral());
        skipAll();
        if (src[pos] === ',') {
          pos++;
          skipAll();
          if (src[pos] === ')') bad('参数列表有多余逗号');
          continue;
        }
        if (src[pos] === ')') { pos++; return args; }
        bad('参数列表格式错误');
      }
    };
    while (pos < n) {
      skipIgnorable();
      if (pos >= n) break;
      if (!(src[pos] === '_' && src[pos + 1] === '.')) bad('块内包含非命令语句');
      pos += 2;
      const methodStart = pos;
      if (!isIdentStart(src[pos])) bad('方法名无效');
      pos++;
      while (isIdentPart(src[pos])) pos++;
      const method = src.slice(methodStart, pos);
      if (!Object.prototype.hasOwnProperty.call(types, method)) bad('不支持的方法');
      skipAll();
      const args = parseArgs();
      const limits = arity[method];
      if (args.length < limits[0] || args.length > limits[1]) bad('参数数量无效');
      if (typeof args[0] !== 'string' || !pathSafe(args[0])) bad('路径为空或包含原型键');
      const horizontal = (ch) => ch === ' ' || ch === '\t' || ch === '\r' || ch === '\f' || ch === '\v';
      let semicolon = false;
      while (pos < n && horizontal(src[pos])) pos++;
      if (src[pos] === ';') { semicolon = true; pos++; }
      while (pos < n && horizontal(src[pos])) pos++;
      let reason = '';
      if (src[pos] === '/' && src[pos + 1] === '/') {
        pos += 2;
        const reasonStart = pos;
        while (pos < n && src[pos] !== '\n') pos++;
        reason = src.slice(reasonStart, pos).trim();
      }
      if (pos < n && src[pos] !== '\n' && !semicolon) bad('命令之间缺少分号或换行');
      if (commands.length >= MAX_COMMANDS) bad('命令数量超过 128 条上限');
      commands.push({ type: types[method], args, reason });
    }
  }
  return commands;
}
