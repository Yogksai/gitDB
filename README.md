# GitDB

локальная минимально рабочая бд на go, без зависимостей, все лежит в одном файле

что умеет
- хранит данные в B+tree на диске, copy-on-write, старая версия дерева никогда не перезаписывается
- переживает вырубание света, запись в две фазы через fsync, после сбоя база всегда целая
- переиспользует освобожденные страницы через free list, файл не пухнет бесконечно
- таблицы со схемой, целые (bigint/int) и строки (text/varchar), составной primary key
- вторичные индексы, обновляются вместе со строкой, можно добавить в уже заполненную таблицу
- range запросы по любому индексу, вперед и назад, по неполному ключу тоже
- транзакции, либо все либо ничего
- параллельные транзакции, читатели работают со снимком и никого не блокируют,
  писатели ловят конфликты и повторяют
- sql как в postgres (его кусок), create table / drop table / create index / select / insert / update / delete,
  where, order by, limit/offset, on conflict do nothing / do update, begin/commit/rollback
- join (inner, cross, через запятую), group by / having, count/sum/min/max/avg, like/ilike
- unique и foreign key (references), проверяются внутри транзакции
- импорт и экспорт csv через \copy, как в psql
- индекс под where выбирается сам
- explain и explain analyze, план по шагам сверху вниз в порядке выполнения, у шага свое время и полоска,
  строки итогом а не средним на проход, внизу подсказки какой индекс создать
- консоль как psql, можно руками а можно скормить файл со скриптом
- веб морда, консоль и просмотр таблиц в браузере

```sh
go test ./...
go run ./cmd/gitdb my.db       # консоль
go run ./cmd/gitdb-web my.db   # веб, http://127.0.0.1:8080
```

```
gitdb=> CREATE TABLE books (id bigint PRIMARY KEY, title text, year int);
CREATE TABLE
gitdb=> CREATE INDEX ON books (year);
CREATE INDEX
gitdb=> INSERT INTO books VALUES (1, 'SICP', 1985), (2, 'DDIA', 2017);
INSERT 0 2
gitdb=> SELECT * FROM books WHERE year > 1990;
 id | title | year
----+-------+------
  2 | DDIA  | 2017
(1 row)
```

```
gitdb=> EXPLAIN ANALYZE SELECT count(*) FROM btc a JOIN btc b
          ON b.ts > a.ts AND b.ts <= a.ts + 600 WHERE a.close = b.close;
                                      QUERY PLAN
---------------------------------------------------------------------------------------
 1. read btc as a
    whole table
    1.7M rows                               558ms    5%  █
 2. for each a: read btc as b
    range on primary key: ts in (a.ts, a.ts + 600]
    1.7M lookups, 17M rows (~10 per a)      11.6s   94%  ███████████████████
    keep if a.close = b.close
    17M -> 7.2M rows (42% kept)
 3. compute count(*)
    1 group                                 206ms    2%  █
 total 12.3s, read 19M rows, returned 1 row

 hint: a.close = b.close is checked row by row, no index of btc starts with close
       CREATE INDEX ON btc (close, ts);
```

слои, каждый знает только про нижние

- `btree` дерево, ноды, split/merge, итератор
- `kv` файл, mmap, free list, транзакции
- `table` таблицы, кодирование ключей, индексы, Scanner
- `ql` парсер и выполнение запросов, join, group by, планировщик
- `csvio` \copy, csv туда и обратно
- `cmd/gitdb` консоль
- `webutil` что нужно только вебу, список таблиц, страницы строк, значения в json
- `web` http сервер, сессии на каждую вкладку, страница без фреймворков
- `cmd/gitdb-web` веб

в вебе слева таблицы, посередине просмотр (только чтение, по 50 строк), справа консоль
менять данные можно только sql в консоли, BEGIN держится пока вкладка жива,
после 10 минут тишины (например вкладку закрыли) транзакция откатывается
авторизации нет, поэтому по умолчанию только localhost

## TO-DO

git для бд, главная фишка, все на copy-on-write (старые корни и так целые на диске)
- [ ] снапшоты, хранить старые корни и делать `select ... as of <версия>`
- [ ] diff двух версий, общие страницы с одинаковым номером пропускать
- [ ] ветки и checkout
- [ ] сборщик мусора (mark and sweep), чтобы старые версии не жрали диск вечно
- [ ] merge веток

дерево
- [ ] отдельный формат для внутренних нод, им не нужны значения
- [ ] большие значения вне ноды (overflow страницы), убрать лимиты 1000/3000 байт
- [ ] pending в транзакции не отдает старые копии нод (DelNode пустой), поэтому одна огромная транзакция
  (create index или update на миллионы строк) жрет гигабайты, сейчас спасают только BATCH в \copy
  и снос пачками в drop table

запросы
- [ ] null, а за ним left/right join
- [ ] alter table, drop index
- [ ] in, between, distinct, подзапросы
- [ ] обычные функции, lower(), length() и тд
- [ ] on delete cascade для внешних ключей
- [ ] order by через индекс, сейчас всегда сортирует в памяти
- [ ] hash join, сейчас join это вложенные циклы (с индексом норм, без индекса квадрат)

остальное
- [ ] тесты на падение, kill -9 посреди записи и проверить что база жива
- [ ] фаззинг парсера и кодирования
- [ ] бенчмарки (Get, Set с коммитом, параллельные читатели)
- [ ] tcp сервер, можно протокол redis взять (RESP)
- [ ] авторизация для веба, хотя бы пароль
- [ ] docker
