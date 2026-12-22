package domain

import "testing"

func TestNormalizePhone(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"formatado", "+55 (11) 99999-9999", "5511999999999"},
		{"só dígitos", "5511999999999", "5511999999999"},
		{"sem dígitos", "abc +-", ""},
		{"vazio", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizePhone(tt.in); got != tt.want {
				t.Errorf("NormalizePhone(%q) = %q, esperado %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMaskPhone(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"com nono dígito", "5511999991234", "****1234"},
		{"formatado", "+55 (11) 99999-1234", "****1234"},
		{"cinco dígitos", "12345", "****2345"},
		{"quatro dígitos", "1234", "****"},
		{"um dígito", "7", "****"},
		{"vazio", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MaskPhone(tt.in); got != tt.want {
				t.Errorf("MaskPhone(%q) = %q, esperado %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSamePhone(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"idênticos", "5511999999999", "5511999999999", true},
		{"formatações diferentes", "+55 (11) 99999-9999", "5511999999999", true},
		{"sem o nono dígito", "5511999999999", "551199999999", true},
		{"nono dígito, outro DDD", "5585987654321", "558587654321", true},
		{"nono dígito com final 6", "5531961234567", "553161234567", true},
		{"números diferentes", "5511999999999", "5511999999998", false},
		{"DDD diferente", "5511999999999", "552199999999", false},
		{"fixo não vira celular", "5511933334444", "551133334444", false},
		{"nono dígito só no Brasil", "4411999999999", "441199999999", false},
		{"sem código do país", "11999999999", "5511999999999", false},
		{"ambos vazios", "", "", false},
		{"um vazio", "5511999999999", "", false},
		{"sem dígitos", "abc", "xyz", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SamePhone(tt.a, tt.b); got != tt.want {
				t.Errorf("SamePhone(%q, %q) = %v, esperado %v", tt.a, tt.b, got, tt.want)
			}
			if got := SamePhone(tt.b, tt.a); got != tt.want {
				t.Errorf("SamePhone(%q, %q) = %v, esperado %v", tt.b, tt.a, got, tt.want)
			}
		})
	}
}
