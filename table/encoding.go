package table

import (
	"bytes"
	"encoding/binary"
)

// Кодирование с сохранением порядка
// хотим чтобы bytes.Compare закодированных ключей = сравнение самих значений,
// тогда range запросы это просто Seek по дереву
//
// int64 big endian и перевернутый знаковый бит, тогда -1 < 0 < 1 и по байтам тоже
// строки через null на конце, тогда "a" < "ab" и в составном ключе ("a","bc") < ("ab","c")
// но нули внутри строки надо экранировать
//   0x00 -> 0x01 0x01
//   0x01 -> 0x01 0x02
// порядок не ломается, а настоящего 0x00 внутри строки больше нет

func escapeString(in []byte) []byte {
	zeros := bytes.Count(in, []byte{0})
	ones := bytes.Count(in, []byte{1})
	if zeros+ones == 0 {
		return in // чаще всего экранировать нечего
	}
	out := make([]byte, len(in)+zeros+ones)
	pos := 0
	for _, ch := range in {
		if ch <= 1 {
			out[pos+0] = 0x01
			out[pos+1] = ch + 1
			pos += 2
		} else {
			out[pos] = ch
			pos += 1
		}
	}
	return out
}

func unescapeString(in []byte) []byte {
	if bytes.IndexByte(in, 1) < 0 {
		return in
	}
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		if in[i] == 0x01 {
			i++
			assert(i < len(in) && (in[i] == 1 || in[i] == 2))
			out = append(out, in[i]-1)
		} else {
			out = append(out, in[i])
		}
	}
	return out
}

func encodeValues(out []byte, vals []Value) []byte {
	for _, val := range vals {
		switch val.Type {
		case TYPE_INT64:
			flipped := uint64(val.I64) + (1 << 63) // минус теперь меньше плюса
			out = binary.BigEndian.AppendUint64(out, flipped)
		case TYPE_BYTES:
			out = append(out, escapeString(val.Str)...)
			out = append(out, 0)
		default:
			panic("what?")
		}
	}
	return out
}

// типы в out уже должны стоять, возвращает то что осталось после прочитанного
func decodeValues(in []byte, out []Value) []byte {
	for i := range out {
		switch out[i].Type {
		case TYPE_INT64:
			out[i].I64 = int64(binary.BigEndian.Uint64(in[:8]) - (1 << 63))
			in = in[8:]
		case TYPE_BYTES:
			end := bytes.IndexByte(in, 0) // внутри экранированной строки нулей нет
			assert(end >= 0)
			out[i].Str = append([]byte{}, unescapeString(in[:end])...) // копия, а не ссылка в страницу
			in = in[end+1:]
		default:
			panic("what?")
		}
	}
	return in
}

// префикс big endian, чтобы ключи одной таблицы лежали рядом
func encodeKey(out []byte, prefix uint32, vals []Value) []byte {
	out = binary.BigEndian.AppendUint32(out, prefix)
	return encodeValues(out, vals)
}

func decodeKey(in []byte, out []Value) {
	rest := decodeValues(in[4:], out)
	assert(len(rest) == 0)
}
