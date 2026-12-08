package compiler

import "testing"

func TestClassSignatureTypes(t *testing.T) {
	for _, one := range []struct {
		signature  string
		super      string
		interfaces []string
		ok         bool
	}{
		{"Ljava/lang/Object;Ljava/util/function/Function<Ljava/lang/String;Ljava/lang/Integer;>;",
			"java.lang.Object", []string{"java.util.function.Function<java.lang.String, java.lang.Integer>"}, true},
		{"Ljava/lang/Object;Ljava/util/Comparator<Ljava/lang/String;>;",
			"java.lang.Object", []string{"java.util.Comparator<java.lang.String>"}, true},
		{"Ljava/util/ArrayList<Ljava/lang/String;>;", "java.util.ArrayList<java.lang.String>", nil, true},
		{"Ljava/lang/Object;Ljava/util/List<*>;",
			"java.lang.Object", []string{"java.util.List<?>"}, true},
		{"Ljava/lang/Object;Ljava/util/List<+Ljava/lang/Number;>;",
			"java.lang.Object", []string{"java.util.List<? extends java.lang.Number>"}, true},
		{"Ljava/lang/Object;Ljava/util/List<-Ljava/lang/Number;>;",
			"java.lang.Object", []string{"java.util.List<? super java.lang.Number>"}, true},
		// A type variable is declared by the class or method around it, and the
		// standalone rendering writes neither's parameters.
		{"Ljava/lang/Object;Ljava/util/function/Function<TT;Ljava/lang/String;>;", "", nil, false},
		// Nothing but a real descriptor letter is a type argument.
		{"Ljava/lang/Object;Ljava/util/function/Function<VLjava/lang/Integer;>;", "", nil, false},
		{"Ljava/lang/Object;Ljava/util/function/Function<<<Ljava/lang/String;>;", "", nil, false},
		{"Ljava/lang/Object;Ljava/util/function/Function<T;Ljava/lang/Integer;>;", "", nil, false},
		{"Ljava/lang/Object;Ljava/util/List<[Ljava/lang/String;>;",
			"java.lang.Object", []string{"java.util.List<java.lang.String[]>"}, true},
		{"Ljava/lang/Object;Ljava/util/Map<Ljava/lang/String;Ljava/util/List<Ljava/lang/Integer;>;>;",
			"java.lang.Object", []string{"java.util.Map<java.lang.String, java.util.List<java.lang.Integer>>"}, true},
		{"Ljava/lang/Object;Lp/Outer<Ljava/lang/String;>.Inner;",
			"java.lang.Object", []string{"p.Outer<java.lang.String>.Inner"}, true},
		// A class with type parameters of its own is not one of these.
		{"<T:Ljava/lang/Object;>Ljava/lang/Object;", "", nil, false},
		{"", "", nil, false},
		{"Ljava/util/List<Ljava/lang/String;", "", nil, false},
	} {
		super, interfaces, ok := classSignatureTypes(one.signature, typeScope{})
		if ok != one.ok || super != one.super || len(interfaces) != len(one.interfaces) {
			t.Errorf("classSignatureTypes(%q) = %q, %q, %v; want %q, %q, %v",
				one.signature, super, interfaces, ok, one.super, one.interfaces, one.ok)
			continue
		}
		for i := range interfaces {
			if interfaces[i] != one.interfaces[i] {
				t.Errorf("classSignatureTypes(%q) interface %d = %q, want %q",
					one.signature, i, interfaces[i], one.interfaces[i])
			}
		}
	}
}

// The type parameters a class declares are the `<T, U>` its signature opens
// with, each with its bound where that is a single one without type arguments
// (#70): the uses are written the erased way, and stay within such a bound.
func TestClassTypeParameters(t *testing.T) {
	for signature, want := range map[string]string{
		"<T:Ljava/lang/Object;>Ljava/lang/Object;":                                  "<T>",
		"<T:Ljava/lang/Object;U:Ljava/lang/Object;>Ljava/lang/Object;":              "<T, U>",
		"<K:Ljava/lang/Object;V:Ljava/lang/Object;>Ljava/util/AbstractMap<TK;TV;>;": "<K, V>",
		"<T:Ljava/lang/Number;>Ljava/lang/Object;":                                  "<T extends java.lang.Number>",
		"<T::Ljava/lang/Runnable;>Ljava/lang/Object;":                               "<T extends java.lang.Runnable>",
		"<E:Ljava/util/Map$Entry;U:TE;V:TU;>Ljava/lang/Object;":                     "<E extends java.util.Map.Entry, U extends E, V extends U>",
		"<TT:Ljava/lang/Number;LT:TTT;>Ljava/lang/Object;":                          "<TT extends java.lang.Number, LT extends TT>",
		// Type arguments in a bound: a class written with raw supertypes is
		// not within it.
		"<T::Ljava/lang/Comparable<TT;>;U:Ljava/lang/Number;>Ljava/lang/Object;": "<T, U extends java.lang.Number>",
		"<E:Ljava/lang/Enum<TE;>;U:TE;>Ljava/lang/Object;":                       "<E, U extends E>",
		"<T:Lp/Outer<Ljava/lang/String;>.Inner;>Ljava/lang/Object;":              "<T>",
		// Several bounds: their members have to agree, and are erased here.
		"<T:Ljava/lang/Number;:Ljava/io/Serializable;>Ljava/lang/Object;": "<T>",
		"<T:Ljava/lang/Object;:Ljava/lang/Runnable;>Ljava/lang/Object;":   "<T>",
		// What source cannot write: a variable the class does not declare, one
		// bounded by itself, a local class, a name that is none.
		"<T:TX;U:Ljava/lang/Number;>Ljava/lang/Object;": "<T, U extends java.lang.Number>",
		"<T:TT;>Ljava/lang/Object;":                     "<T>",
		"<T:TU;U:TT;>Ljava/lang/Object;":                "<T, U>",
		"<T:Lp/Outer$1Local;>Ljava/lang/Object;":        "<T>",
		"<T:L;>Ljava/lang/Object;":                      "<T>",
		"<T:La/;>Ljava/lang/Object;":                    "<T>",
		"<T:La//b;>Ljava/lang/Object;":                  "<T>",
		"<T:L1;>Ljava/lang/Object;":                     "<T>",
		"<T:La/do;>Ljava/lang/Object;":                  "<T>",
	} {
		got, ok := classTypeParameters(signature, typeScope{}, false)
		if !ok || got != want {
			t.Errorf("%s -> %q %v, want %q", signature, got, ok, want)
		}
	}
	// A nested class written on its own.
	if got, _ := classTypeParameters("<T:Ljava/lang/Number;>Ljava/lang/Object;", typeScope{}, true); got != "<T>" {
		t.Errorf("written alone: %q, want <T>", got)
	}
	// A class with none says none, and so does a member's signature.
	for _, signature := range []string{"Ljava/lang/Object;", "(I)V", "", "<T:Ljava/lang/Object;", "<:Ljava/lang/Object;>Ljava/lang/Object;"} {
		if got, ok := classTypeParameters(signature, typeScope{}, false); ok {
			t.Errorf("%q -> %q, want none", signature, got)
		}
	}
}
