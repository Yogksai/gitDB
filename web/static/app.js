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
        "таблицы слева только для чтения, менять через sql тут",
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

// после изменений в консоли перечитываем список и открытую страницу
async function refresh() {
  try {
    await loadTables();
    if (state.current) await openTable(state.current, state.offset);
  } catch (err) {
    print("ERROR:  " + err.message, "error");
  }
}

print("gitdb, sql как в postgres. \\? помощь", "notice");
print("");
refresh();
