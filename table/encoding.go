package table

import "encoding/binary"

// пока самое тупое кодирование
// int64 это 8 байт, строка это длина 4 байта + сами байты
// для значений норм, а для ключей порядок сортировки будет кривой, потом переделать

func encodeValues(out []byte, vals []Value) []byte {
	for _, val := range vals {
		switch val.Type {
		case TYPE_INT64:
			out = binary.LittleEndian.AppendUint64(out, uint64(val.I64))
		case TYPE_BYTES:
			out = binary.LittleEndian.AppendUint32(out, uint32(len(val.Str)))
			out = append(out, val.Str...)
		default:
			panic("what?")
		}
	}
	return out
}

// типы в out уже должны стоять, по ним понимаем что читать
func decodeValues(in []byte, out []Value) {
	for i := range out {
		switch out[i].Type {
		case TYPE_INT64:
			out[i].I64 = int64(binary.LittleEndian.Uint64(in))
			in = in[8:]
		case TYPE_BYTES:
			size := binary.LittleEndian.Uint32(in)
			out[i].Str = append([]byte{}, in[4:4+size]...) // копия, а не ссылка в страницу
			in = in[4+size:]
		default:
			panic("what?")
		}
	}
	assert(len(in) == 0)
}

// префикс big endian, чтобы ключи одной таблицы лежали рядом
func encodeKey(out []byte, prefix uint32, vals []Value) []byte {
	out = binary.BigEndian.AppendUint32(out, prefix)
	return encodeValues(out, vals)
}
