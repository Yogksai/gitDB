-- 1. строка по primary key из 1.5M заказов, спуск по дереву
SELECT o_orderkey, o_custkey, o_orderdate, o_totalprice / 100 AS price, o_orderpriority
FROM orders WHERE o_orderkey = 1000000;


-- 2. составной pk (l_orderkey, l_linenumber)
SELECT l_linenumber, l_quantity, l_extendedprice / 100 AS price, l_discount, l_shipdate, l_shipmode
FROM lineitem WHERE l_orderkey = 1000005;


-- 3. вторичный индекс по дате + агрегаты
SELECT count(*), sum(o_totalprice) / 100 AS total, min(o_totalprice) / 100 AS min,
       max(o_totalprice) / 100 AS max, avg(o_totalprice) / 100 AS avg
FROM orders WHERE o_orderdate = '1995-03-15';


-- 4. join, все заказы клиента через индекс o_custkey 
SELECT c.c_name, o.o_orderkey, o.o_orderdate, o.o_totalprice / 100 AS price
FROM customer c JOIN orders o ON o.o_custkey = c.c_custkey
WHERE c.c_custkey = 1234
ORDER BY o.o_orderdate;


-- 5. join четырех таблиц, что в заказе, у кого купили и откуда поставщик
SELECT l.l_linenumber, p.p_name, s.s_name, n.n_name, l.l_quantity
FROM lineitem l
JOIN part p ON p.p_partkey = l.l_partkey
JOIN supplier s ON s.s_suppkey = l.l_suppkey
JOIN nation n ON n.n_nationkey = s.s_nationkey
WHERE l.l_orderkey = 1000005;


-- 6. group by через три таблицы, сколько поставщиков в каждом регионе
SELECT r.r_name, count(*) AS suppliers, sum(s.s_acctbal) / 100 AS balance
FROM region r
JOIN nation n ON n.n_regionkey = r.r_regionkey
JOIN supplier s ON s.s_nationkey = n.n_nationkey
GROUP BY r.r_name
ORDER BY suppliers DESC;


-- 7. ilike без учета регистра, полный проход по 200K деталей
SELECT p_partkey, p_name, p_retailprice / 100 AS price
FROM part WHERE p_name ILIKE 'FOREST%' AND p_size = 1
ORDER BY p_retailprice DESC LIMIT 5;


-- 8. group by + having по одному дню отгрузок
SELECT l_shipmode, count(*) AS items, sum(l_quantity) AS qty
FROM lineitem WHERE l_shipdate = '1995-06-17'
GROUP BY l_shipmode
HAVING count(*) > 310
ORDER BY items DESC;


-- 9. explain analyze, план по шагам
EXPLAIN ANALYZE
SELECT l.l_linenumber, p.p_name, s.s_name, n.n_name
FROM lineitem l
JOIN part p ON p.p_partkey = l.l_partkey
JOIN supplier s ON s.s_suppkey = l.l_suppkey
JOIN nation n ON n.n_nationkey = s.s_nationkey
WHERE l.l_orderkey = 1000005;


-- 10. explain без запуска, индекса под where нет, и он сам подсказывает какой создать
EXPLAIN SELECT * FROM lineitem WHERE l_shipmode = 'AIR' AND l_quantity = 50;


-- 11. ограничения, региона 9 нет, внешний ключ не пустит (ошибка тут и должна быть)
INSERT INTO nation VALUES (25, 'ATLANTIS', 9, 'такого региона нет');

-- а такой регион уже есть, on conflict молча пропускает, INSERT 0 0
INSERT INTO region VALUES (0, 'AFRICA', 'дубль') ON CONFLICT DO NOTHING;


-- 12. транзакция, внутри видно свое изменение, после ROLLBACK его нет
-- фишка, открой вторую вкладку между UPDATE и ROLLBACK, там будет старое имя (снимок)
BEGIN;
UPDATE region SET r_name = 'MORDOR' WHERE r_regionkey = 4;
SELECT r_regionkey, r_name FROM region;
ROLLBACK;
SELECT r_regionkey, r_name FROM region;
