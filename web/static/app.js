// весь фронт, без фреймворков
// данные из базы вставляем только через textContent, никакого innerHTML, а то '<script>' в строке сделает больно

const $ = (id) => document.getElementById(id);

const PAGE_SIZE = 50;
const HISTORY_KEY = "gitdb-history";
const HISTORY_MAX = 200;

const state = {
  session: sessionStorage.getItem("gitdb-session") || "", // своя сессия у каждой вкладки
  inTransaction: false,
  tables: [],
  current: null, // какая таблица открыта справа
  offset: 0,
  detail: null, // вместо таблицы открыт коммит {kind: "commit", id} или ветка {kind: "branch", name}
  branches: [],
  currentBranch: "",
  history: JSON.parse(localStorage.getItem(HISTORY_KEY) || "[]"),
  historyPos: 0,
  draft: "", // что было набрано до того как полезли в историю
  busy: false,
};
state.historyPos = state.history.length;

async function api(path, body) {
  const options = body === undefined ? {} : {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  };
  const response = await fetch(path, options);
  const data = await response.json().catch(() => ({ error: response.statusText }));
  if (!response.ok) {
    const err = new Error(data.error || response.statusText);
    err.status = response.status;
    throw err;
  }
  return data;
}

// значения

function cellText(cell) {
  return cell.type === "hex" ? "\\x" + cell.value : cell.value; // как bytea в postgres
}

const textCell = (value) => ({ type: "text", value: String(value) });

// табличка как в psql
//  id | name
// ----+------
//   1 | alice
// (1 row)
function formatTable(columns, rows) {
  const len = (text) => [...text].length; // по символам, а не по байтам utf-16
  const widths = columns.map(len);
  const numeric = columns.map(() => false);
  const cells = rows.map((row) =>
    row.map((cell, i) => {
      const text = cellText(cell);
      widths[i] = Math.max(widths[i], len(text));
      if (cell.type === "int") numeric[i] = true;
      return text;
    })
  );
  const header = columns.map((name, i) => {
    const gap = widths[i] - len(name);
    return " ".repeat(Math.floor(gap / 2)) + name + " ".repeat(gap - Math.floor(gap / 2));
  });
  const lines = [
    (" " + header.join(" | ")).trimEnd(),
    widths.map((w) => "-".repeat(w + 2)).join("+"),
  ];
  for (const row of cells) {
    const padded = row.map((text, i) => {
      const gap = " ".repeat(widths[i] - len(text));
      return numeric[i] ? gap + text : text + gap;
    });
    lines.push((" " + padded.join(" | ")).trimEnd());
  }
  lines.push(rows.length === 1 ? "(1 row)" : `(${rows.length} rows)`);
  return lines.join("\n");
}

// консоль

function print(text, kind) {
  const span = document.createElement("span");
  if (kind) span.className = kind;
  span.textContent = text + "\n";
  $("output").append(span);
  $("output").scrollTop = $("output").scrollHeight;
}

function promptText() {
  return state.inTransaction ? "gitdb=*>" : "gitdb=>";
}

function setTransaction(inTransaction) {
  state.inTransaction = inTransaction;
  $("prompt").textContent = promptText();
  $("tx-hint").hidden = !(inTransaction && state.current);
}

function echo(text) {
  // первая строка с приглашением, остальные как продолжение
  const lines = text.split("\n");
  const prompt = promptText();
  const cont = prompt.replace("=", "-");
  print(lines.map((line, i) => (i === 0 ? prompt : cont) + " " + line).join("\n"), "echo");
}

async function run() {
  const text = $("input").value.trim();
  if (!text || state.busy) return;
  echo(text);
  remember(text);
  $("input").value = "";
  resizeInput();

  if (text.startsWith("\\")) {
    metaCommand(text);
    return;
  }

  state.busy = true;
  $("run").disabled = true;
  try {
    const sent = state.session;
    const data = await api("/api/query", { sql: text, session: sent });
    if (sent && data.session !== sent && state.inTransaction) {
      print("сессия протухла, сервер откатил незакоммиченную транзакцию", "notice");
    }
    state.session = data.session;
    sessionStorage.setItem("gitdb-session", data.session);

    let changed = false;
    for (const result of data.results) {
      if (result.columns) {
        print(formatTable(result.columns, result.rows || []));
        if (result.truncated) print("(показаны первые строки, остальные обрезаны, добавь LIMIT)", "notice");
        print("");
        if (result.tag === "CALL") changed = true; // gitdb_commit и gitdb_restore отвечают строкой, но меняют базу
      } else {
        print(result.tag);
        changed = true;
      }
    }
    if (data.error) print("ERROR:  " + data.error, "error");
    setTransaction(data.in_transaction);
    if (changed) await refresh();
  } catch (err) {
    print("ERROR:  " + err.message, "error");
  } finally {
    state.busy = false;
    $("run").disabled = false;
    $("input").focus();
  }
}

// \команды как в psql, только те что тут имеют смысл
function metaCommand(text) {
  const [command, arg] = text.replace(/;$/, "").split(/\s+/);
  switch (command) {
    case "\\?":
      print([
        "\\dt          список таблиц",
        "\\d имя       колонки, индексы и внешние ключи таблицы",
        "\\copy t from 'f.csv' csv header   загрузить csv (файл выберешь в окне)",
        "\\copy t to 'f.csv' csv header     скачать таблицу в csv",
        "\\copy (select ...) to 'f.csv' csv header   скачать результат запроса",
        "\\?           эта помощь",
        "ctrl+l       очистить экран",
        "↑ ↓          история",
        "",
        "create branch test; set gitdb.branch = test;   ветка и переход на нее",
        "merge branch test;   влить test в текущую (пока только fast-forward)",
        "select * from gitdb_diff('books', 'main', 'test');   что отличается",
        "delete from gitdb_log where id < 500;   почистить историю коммитов",
        "",
        "select * from gitdb_status;   что не закоммичено (построчно: gitdb_diff('books', 'HEAD'))",
        "call gitdb_commit('сообщение');   закоммитить",
        "call gitdb_restore();   выкинуть незакоммиченное",
        "call gitdb_restore('a1b2c3d4');   данные как в коммите (id, hash или ветка)",
        "set gitdb.commit_mode = auto;   коммит на каждую транзакцию (manual: только руками)",
        "",
        "таблицы, коммиты и ветки слева только для чтения, менять через sql тут",
      ].join("\n"));
      break;
    case "\\dt":
    case "\\d":
      if (command === "\\d" && arg) {
        describe(arg);
        break;
      }
      if (state.tables.length === 0) {
        print("Did not find any relations.");
        break;
      }
      print(formatTable(
        ["name", "columns", "indexes"],
        state.tables.map((t) => [textCell(t.name), textCell(t.columns.length), textCell(t.indexes.length)])
      ));
      print("");
      break;
    case "\\copy":
      copyCommand(text);
      break;
    default:
      print(`invalid command ${command}, try \\? for help`, "error");
  }
}

function describe(name) {
  const table = state.tables.find((t) => t.name === name.toLowerCase().replace(/^"|"$/g, ""));
  if (!table) {
    print(`Did not find any relation named "${name}".`, "error");
    return;
  }
  print(`Table "${table.name}"`);
  print(formatTable(
    ["Column", "Type"],
    table.columns.map((c) => [textCell(c.name), textCell(c.type)])
  ).replace(/\n\(\d+ rows?\)$/, ""));
  print("Indexes:");
  const pkey = table.columns.filter((c) => c.primary_key).map((c) => c.name);
  print(`    "${table.name}_pkey" PRIMARY KEY (${pkey.join(", ")})`);
  for (const index of table.indexes) {
    print(index.unique
      ? `    "${table.name}_${index.columns.join("_")}_key" UNIQUE (${index.columns.join(", ")})`
      : `    (${index.columns.join(", ")})`);
  }
  if (table.foreign_keys.length) {
    print("Foreign-key constraints:");
    for (const fk of table.foreign_keys) {
      print(`    "${table.name}_${fk.columns.join("_")}_fkey" FOREIGN KEY (${fk.columns.join(", ")}) REFERENCES ${fk.table}(${fk.ref_columns.join(", ")})`);
    }
  }
  const referencedBy = state.tables.filter((t) => t.foreign_keys.some((fk) => fk.table === table.name));
  if (referencedBy.length) {
    print("Referenced by:");
    for (const t of referencedBy) print(`    TABLE "${t.name}"`);
  }
  print("");
}

// \copy, файл выбирается в окне браузера, сервер файлы с диска не трогает
function copyCommand(text) {
  if (state.inTransaction) {
    print("ERROR:  \\copy inside a transaction is not supported, COMMIT or ROLLBACK first", "error");
    return;
  }
  // куски в 'кавычках' и (запросе) выкидываем, чтобы from внутри них не запутал
  const bare = text.replace(/'[^']*'/g, "''");
  const exporting = /^\\copy\s*\(/i.test(bare) || /\sto\s/i.test(bare);
  const url = `/api/copy?command=${encodeURIComponent(text)}&session=${encodeURIComponent(state.session)}`;
  if (exporting) {
    downloadCopy(url);
    return;
  }
  // окно выбора файла можно открыть только прямо из нажатия клавиши, поэтому тут без await
  const picker = document.createElement("input");
  picker.type = "file";
  picker.accept = ".csv,text/csv,text/plain";
  picker.addEventListener("change", () => uploadCopy(url, picker.files[0]));
  picker.addEventListener("cancel", () => print("отменено", "notice"));
  print("выбери csv файл...", "notice");
  picker.click();
}

async function uploadCopy(url, file) {
  if (!file) return;
  try {
    const response = await fetch(url, { method: "POST", body: file });
    const data = await response.json();
    if (data.error) {
      print("ERROR:  " + data.error, "error");
      if (data.count > 0) print(`(${data.count} строк уже закоммичено пачками до ошибки)`, "notice");
    } else {
      print(data.tag);
    }
    await refresh();
  } catch (err) {
    print("ERROR:  " + err.message, "error");
  }
}

async function downloadCopy(url) {
  try {
    const response = await fetch(url);
    if (!response.ok) {
      const data = await response.json().catch(() => ({ error: response.statusText }));
      print("ERROR:  " + data.error, "error");
      return;
    }
    const name = /filename="?([^";]+)"?/.exec(response.headers.get("Content-Disposition") || "")?.[1] || "export.csv";
    const link = document.createElement("a");
    link.href = URL.createObjectURL(await response.blob());
    link.download = name;
    link.click();
    URL.revokeObjectURL(link.href);
    print(`COPY ${response.headers.get("X-Copy-Count")}`);
  } catch (err) {
    print("ERROR:  " + err.message, "error");
  }
}

function remember(text) {
  if (state.history[state.history.length - 1] !== text) {
    state.history.push(text);
    state.history = state.history.slice(-HISTORY_MAX);
    localStorage.setItem(HISTORY_KEY, JSON.stringify(state.history));
  }
  state.historyPos = state.history.length;
  state.draft = "";
}

function historyMove(step) {
  const pos = state.historyPos + step;
  if (pos < 0 || pos > state.history.length) return;
  if (state.historyPos === state.history.length) state.draft = $("input").value;
  state.historyPos = pos;
  $("input").value = pos === state.history.length ? state.draft : state.history[pos];
  resizeInput();
}

function resizeInput() {
  const lines = $("input").value.split("\n").length;
  $("input").rows = Math.min(12, Math.max(3, lines));
}

$("input").addEventListener("keydown", (event) => {
  const input = $("input");
  const atStart = input.selectionStart === 0 && input.selectionEnd === 0;
  const atEnd = input.selectionStart === input.value.length;
  const oneLine = !input.value.includes("\n");

  if (event.key === "Enter" && !event.shiftKey) {
    const text = input.value.trim();
    // как в psql, enter выполняет только законченный запрос, иначе просто новая строка
    if (event.ctrlKey || event.metaKey || text.endsWith(";") || text.startsWith("\\")) {
      event.preventDefault();
      run();
    }
  } else if (event.key === "ArrowUp" && (atStart || oneLine)) {
    event.preventDefault();
    historyMove(-1);
  } else if (event.key === "ArrowDown" && (atEnd || oneLine)) {
    event.preventDefault();
    historyMove(+1);
  } else if (event.key === "l" && event.ctrlKey) {
    event.preventDefault();
    $("output").textContent = "";
  }
});
$("input").addEventListener("input", resizeInput);
$("input-form").addEventListener("submit", (event) => {
  event.preventDefault();
  run();
});

// таблицы, только чтение

async function loadTables() {
  const data = await api("/api/tables");
  state.tables = data.tables;
  $("database").textContent = data.database;
  document.title = "gitdb · " + data.database;

  const list = $("table-list");
  list.textContent = "";
  for (const table of data.tables) {
    const li = document.createElement("li");
    li.textContent = table.name;
    li.classList.toggle("active", table.name === state.current);
    li.addEventListener("click", () => openTable(table.name, 0));
    list.append(li);
  }
  $("no-tables").hidden = data.tables.length > 0;
}

async function openTable(name, offset) {
  let page;
  try {
    page = await api(`/api/tables/${encodeURIComponent(name)}?offset=${offset}&limit=${PAGE_SIZE}`);
  } catch (err) {
    if (err.status === 404) {
      closeTable();
      return;
    }
    throw err;
  }
  state.current = name;
  state.offset = offset;
  state.detail = null;
  $("status").classList.remove("active");
  showView("table");
  for (const li of $("table-list").children) li.classList.toggle("active", li.textContent === name);

  $("viewer-title").textContent = name;
  renderSchema(page.table);
  renderRows(page.table.columns, page.rows);

  const shown = page.rows.length;
  $("pager").hidden = false;
  $("page-info").textContent = shown ? `строки ${offset + 1}–${offset + shown}` : "строк нет";
  $("prev").disabled = offset === 0;
  $("next").disabled = !page.has_more;
  setTransaction(state.inTransaction);
}

function closeTable() {
  state.current = null;
  showView("table");
  $("viewer-title").textContent = "выбери таблицу слева";
  $("schema").hidden = true;
  $("pager").hidden = true;
  $("rows").textContent = "";
  setTransaction(state.inTransaction);
}

// id bigint pk · name text · age bigint
// индексы (age)
function renderSchema(table) {
  const schema = $("schema");
  schema.textContent = "";
  // ссылку из одной колонки показываем прямо у колонки, user_id bigint → users
  const references = {};
  for (const fk of table.foreign_keys) {
    if (fk.columns.length === 1) references[fk.columns[0]] = fk.table;
  }
  table.columns.forEach((column, i) => {
    if (i > 0) schema.append(" · ");
    const span = document.createElement("span");
    span.textContent = `${column.name} ${column.type}` + (column.primary_key ? " pk" : "") +
      (references[column.name] ? ` → ${references[column.name]}` : "");
    if (column.primary_key) span.className = "pk";
    schema.append(span);
  });
  const extra = [];
  if (table.indexes.length) {
    extra.push("индексы " + table.indexes.map((index) =>
      (index.unique ? "unique " : "") + `(${index.columns.join(", ")})`).join(" "));
  }
  const multiColumn = table.foreign_keys.filter((fk) => fk.columns.length > 1);
  if (multiColumn.length) {
    extra.push("ссылки " + multiColumn.map((fk) => `(${fk.columns.join(", ")}) → ${fk.table}`).join(" "));
  }
  for (const text of extra) {
    const line = document.createElement("div");
    line.className = "dim";
    line.textContent = text;
    schema.append(line);
  }
  schema.hidden = false;
}

function renderRows(columns, rows) {
  const tableEl = $("rows");
  tableEl.textContent = "";
  const head = tableEl.createTHead().insertRow();
  for (const column of columns) {
    const th = document.createElement("th");
    th.textContent = column.name;
    head.append(th);
  }
  const body = tableEl.createTBody();
  for (const row of rows) {
    const tr = body.insertRow();
    for (const cell of row) {
      const td = tr.insertCell();
      td.className = cell.type;
      td.textContent = cellText(cell);
    }
  }
}

$("prev").addEventListener("click", () => openTable(state.current, Math.max(0, state.offset - PAGE_SIZE)));
$("next").addEventListener("click", () => openTable(state.current, state.offset + PAGE_SIZE));

// после изменений в консоли перечитываем списки и то что открыто посередине
// (коммит не перечитываем: он уже не поменяется)
async function refresh() {
  try {
    await loadTables();
    await loadBranches();
    await loadStatus();
    await loadCommits();
    if (state.current) await openTable(state.current, state.offset);
    else if (state.detail?.kind === "branch") await openBranch(state.detail.name);
    else if (state.detail?.kind === "status") {
      // закоммитили из формы: показываем сам новый коммит
      const first = $("commit-list").firstElementChild;
      if (state.status.tables.length === 0 && first) await openCommit(Number(first.dataset.id));
      else openStatus();
    }
  } catch (err) {
    print("ERROR:  " + err.message, "error");
  }
}

// вкладки слева

function showTab(tab) {
  for (const button of document.querySelectorAll(".tab")) {
    button.classList.toggle("active", button.dataset.tab === tab);
  }
  for (const name of ["tables", "commits", "branches"]) {
    $("pane-" + name).hidden = name !== tab;
  }
}

for (const button of document.querySelectorAll(".tab")) {
  button.addEventListener("click", () => showTab(button.dataset.tab));
}

// посередине либо таблица, либо коммит / ветка
function showView(view) {
  $("table-view").hidden = view !== "table";
  $("detail").hidden = view === "table";
}

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function plural(n, one, few, many) {
  const mod10 = n % 10, mod100 = n % 100;
  if (mod10 === 1 && mod100 !== 11) return `${n} ${one}`;
  if (mod10 >= 2 && mod10 <= 4 && (mod100 < 10 || mod100 >= 20)) return `${n} ${few}`;
  return `${n} ${many}`;
}

// коммиты текущей ветки

// главный ярлык hash, как в git: id это версия kv, в manual он прыгает (1, 57, 130)
function commitItem(commit, onClick) {
  const li = el("li", "commit");
  li.dataset.id = commit.id;
  const head = el("div");
  head.append(el("span", "", `${commit.hash.slice(0, 8)} `), el("span", "dim", `${commit.id}`));
  const counts = [];
  if (commit.rows_added) counts.push(el("span", "plus", ` +${commit.rows_added}`));
  if (commit.rows_updated) counts.push(el("span", "mod", ` ~${commit.rows_updated}`));
  if (commit.rows_deleted) counts.push(el("span", "minus", ` -${commit.rows_deleted}`));
  head.append(...counts);
  li.append(head, el("div", "msg", commit.message.replace(/\s+/g, " ")));
  li.title = commit.time;
  li.addEventListener("click", onClick);
  return li;
}

async function loadCommits() {
  const data = await api("/api/commits");
  const list = $("commit-list");
  list.textContent = "";
  for (const commit of data.commits) {
    const li = commitItem(commit, () => openCommit(commit.id));
    li.classList.toggle("active", state.detail?.kind === "commit" && state.detail.id === commit.id);
    list.append(li);
  }
  $("no-commits").hidden = data.commits.length > 0;
}

function markActive(listId, match) {
  for (const li of $(listId).children) li.classList.toggle("active", match(li));
}

// незакоммиченное в текущей ветке

function changeCounts(item) {
  const counts = [];
  if (item.added) counts.push(el("span", "plus", ` +${item.added}`));
  if (item.changed) counts.push(el("span", "mod", ` ~${item.changed}`));
  if (item.removed) counts.push(el("span", "minus", ` -${item.removed}`));
  return counts;
}

async function loadStatus() {
  state.status = await api("/api/status");
  const { tables, mode } = state.status;
  const box = $("status");
  box.textContent = "";
  box.classList.toggle("dirty", tables.length > 0);
  box.classList.toggle("active", state.detail?.kind === "status");
  const tab = document.querySelector('.tab[data-tab="commits"]');
  tab.textContent = "коммиты";
  if (tables.length === 0) {
    box.append(el("div", "dim", `все закоммичено · ${mode}`));
    return;
  }
  tab.append(el("span", "dot", " •"));
  box.append(el("div", "head", `● не закоммичено · ${plural(tables.length, "таблица", "таблицы", "таблиц")}`));
  const line = el("div", "tables");
  for (const table of tables) {
    const mark = { added: "+", removed: "-", changed: "" }[table.status];
    line.append(el("span", "", ` ${mark}${table.name}`), ...changeCounts(table));
  }
  box.append(line);
}

$("status").addEventListener("click", () => {
  if (state.status?.tables.length) openStatus();
});

function sqlString(text) {
  return `'${text.replace(/'/g, "''")}'`;
}

// что не закоммичено, построчно, форма коммита и кнопка выкинуть
function openStatus() {
  const { tables, mode, branch, head } = state.status;
  state.current = null;
  state.detail = { kind: "status" };
  markActive("table-list", () => false);
  markActive("commit-list", () => false);
  markActive("branch-list", () => false);
  $("status").classList.add("active");
  showView("detail");
  $("viewer-title").textContent = `не закоммичено в ${branch}`;
  const detail = $("detail");
  detail.textContent = "";
  detail.append(el("div", "meta dim", `от последнего коммита ${head || "(коммитов нет)"} · режим ${mode}`));
  if (tables.length === 0) {
    detail.append(el("div", "dim", "все закоммичено"));
    return;
  }

  const form = el("form", "commit-form");
  const input = el("input");
  input.placeholder = "сообщение коммита";
  input.spellcheck = false;
  const submit = el("button", "", "закоммитить");
  submit.type = "submit";
  form.append(input, submit);
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    const message = input.value.trim();
    if (!message) {
      input.focus();
      return;
    }
    runInConsole(`call gitdb_commit(${sqlString(message)});`);
  });
  detail.append(form);

  const actions = el("div", "actions");
  const discard = el("button", "link", "выкинуть изменения");
  discard.type = "button";
  discard.title = "call gitdb_restore();";
  discard.addEventListener("click", () => {
    if (confirm("Выкинуть все незакоммиченное? Вернуть будет нельзя.")) runInConsole("call gitdb_restore();");
  });
  actions.append(discard);
  detail.append(actions);

  for (const table of tables) renderTableDiff(detail, table);
  input.focus();
}

// коммит: что поменял по сравнению с родителем
async function openCommit(id) {
  state.current = null;
  state.detail = { kind: "commit", id };
  $("status").classList.remove("active");
  markActive("table-list", () => false);
  markActive("commit-list", (li) => Number(li.dataset.id) === id);
  markActive("branch-list", () => false);
  showView("detail");
  $("viewer-title").textContent = `коммит ${id}`;
  const detail = $("detail");
  detail.textContent = "";
  let data;
  try {
    data = await api(`/api/commits/${id}`);
  } catch (err) {
    // чаще всего коммит или его родитель выпал из окна keep_commits
    detail.append(el("div", "error", err.message));
    return;
  }
  if (state.detail?.id !== id) return; // пока грузили, кликнули другой
  const commit = data.commit;
  const short = commit.hash.slice(0, 8);
  $("viewer-title").textContent = `коммит ${short} · ${commit.id}`;

  const meta = el("div", "meta");
  meta.append(
    el("div", "dim", `${commit.time} · родитель ${commit.parent || "нет"} · ${commit.hash}`),
    el("div", "message", commit.message),
  );
  if (commit.changes) meta.append(el("div", "dim", commit.changes));
  detail.append(meta);

  // откат это новая транзакция, история не теряется (в manual потом gitdb_commit)
  const actions = el("div", "actions");
  const restore = el("button", "link", "откатиться сюда");
  restore.type = "button";
  restore.title = `call gitdb_restore('${short}');`;
  restore.addEventListener("click", () => {
    const dirty = state.status?.tables.length > 0;
    if (dirty && !confirm("Есть незакоммиченное, откат его выкинет. Продолжить?")) return;
    runInConsole(`call gitdb_restore('${short}');`);
  });
  actions.append(restore);
  detail.append(actions);

  if (data.tables.length === 0) {
    detail.append(el("div", "dim", "в пользовательских таблицах ничего не поменялось"));
  }
  for (const table of data.tables) renderTableDiff(detail, table);
}

// + books (новая таблица)   - old (удалена)   ~ books +2 ~1 -1
function renderTableDiff(detail, table) {
  const title = el("h3");
  if (table.status === "added") {
    title.append(el("span", "plus", `+ ${table.name}`), el("span", "dim", "  новая таблица"));
  } else if (table.status === "removed") {
    title.append(el("span", "minus", `- ${table.name}`), el("span", "dim", "  таблица удалена"));
  } else {
    title.append(el("span", "mod", `~ ${table.name}`));
  }
  const counts = [];
  if (table.added) counts.push(el("span", "plus", ` +${table.added}`));
  if (table.changed) counts.push(el("span", "mod", ` ~${table.changed}`));
  if (table.removed) counts.push(el("span", "minus", ` -${table.removed}`));
  if (counts.length) title.append(el("span", "", "  "), ...counts);
  for (const index of table.indexes || []) title.append(el("span", "dim", `  ${index}`));
  detail.append(title);

  if (table.error) {
    detail.append(el("div", "error", `колонки поменялись, строки не сравнить (${table.error})`));
    return;
  }
  if (table.rows.length === 0) {
    if (table.status !== "changed") detail.append(el("div", "dim", "строк нет"));
    return;
  }
  const wrap = el("div", "scroll-x");
  const tableEl = el("table");
  const head = tableEl.createTHead().insertRow();
  head.append(el("th", "", ""));
  for (const column of table.columns) head.append(el("th", "", column));
  const body = tableEl.createTBody();
  // before это строка как была (красная), after как стала (зеленая), как поменянная строка в git diff
  const marks = { added: ["+", "add"], removed: ["-", "del"], before: ["-", "del"], after: ["+", "add"] };
  for (const row of table.rows) {
    const [mark, cls] = marks[row.kind];
    const tr = body.insertRow();
    tr.className = cls;
    const markCell = tr.insertCell();
    markCell.className = "mark";
    markCell.textContent = mark;
    for (const cell of row.cells) {
      const td = tr.insertCell();
      td.className = cell.type;
      td.textContent = cellText(cell);
    }
  }
  wrap.append(tableEl);
  detail.append(wrap);
  if (table.total > table.rows.length) {
    detail.append(el("div", "dim", `показаны первые ${table.rows.length} строк из ${table.total}, остальное через gitdb_diff в консоли`));
  }
}

// ветки

async function loadBranches() {
  const data = await api("/api/branches");
  state.branches = data.branches;
  const current = data.branches.find((b) => b.current);
  state.currentBranch = current ? current.name : "";
  $("branch-label").textContent = state.currentBranch ? `⎇ ${state.currentBranch}` : "";

  const list = $("branch-list");
  list.textContent = "";
  for (const branch of data.branches) {
    const li = el("li");
    li.dataset.name = branch.name;
    li.append(el("span", branch.current ? "current" : "", (branch.current ? "* " : "  ") + branch.name));
    li.append(el("span", "dim", branch.head ? `${branch.head}` : ""));
    li.classList.toggle("active", state.detail?.kind === "branch" && state.detail.name === branch.name);
    li.addEventListener("click", () => openBranch(branch.name));
    list.append(li);
  }
}

// команда уходит в консоль, чтобы было видно что выполнилось и что ответила база
function runInConsole(sql) {
  $("input").value = sql;
  run();
}

async function openBranch(name) {
  const branch = state.branches.find((b) => b.name === name);
  if (!branch) {
    state.detail = null;
    closeTable();
    return;
  }
  state.current = null;
  state.detail = { kind: "branch", name };
  $("status").classList.remove("active");
  markActive("table-list", () => false);
  markActive("commit-list", () => false);
  markActive("branch-list", (li) => li.dataset.name === name);
  showView("detail");
  $("viewer-title").textContent = `ветка ${name}`;

  const data = await api(`/api/commits?branch=${encodeURIComponent(name)}`);
  if (state.detail?.name !== name) return;
  const detail = $("detail");
  detail.textContent = "";
  const info = [];
  if (branch.current) info.push("текущая");
  info.push(branch.head ? `последний коммит ${branch.head}` : "коммитов нет");
  if (branch.fork) info.push(`ответвлена после ${branch.fork}`);
  detail.append(el("div", "meta dim", info.join(" · ")));

  // кнопки только подставляют sql в консоль
  const quoted = `'${name}'`;
  const actions = el("div", "actions");
  const action = (text, sql) => {
    const button = el("button", "link", text);
    button.type = "button";
    button.title = sql;
    button.addEventListener("click", () => runInConsole(sql));
    actions.append(button);
  };
  if (!branch.current) {
    action("перейти", `set gitdb.branch = ${quoted};`);
    action(`влить в ${state.currentBranch}`, `merge branch ${quoted};`);
    action("удалить", `drop branch ${quoted};`);
  }
  action("новая ветка отсюда", branch.current ? "create branch new_branch;" : `set gitdb.branch = ${quoted}; create branch new_branch;`);
  detail.append(actions);

  detail.append(el("div", "dim", data.commits.length ? "коммиты, новые сверху:" : ""));
  const list = el("ul", "list");
  for (const commit of data.commits) list.append(commitItem(commit, () => openCommit(commit.id)));
  detail.append(list);
}

print("gitdb, sql как в postgres. \\? помощь", "notice");
print("");
refresh();
