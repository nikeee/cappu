package compiler

import (
	"strings"
	"testing"
)

var outlineFixture = map[string]string{
	"p/Account.java": `package p;

import java.util.List;
import java.util.Map;

public class Account {
  public static final int LIMIT = 100;
  private long cents;

  static {
    System.out.println("loaded");
  }

  public Account(long cents) {
    this.cents = cents;
  }

  public long deposit(long amount) {
    if (amount <= 0) {
      throw new IllegalArgumentException("amount");
    }
    cents += amount;
    return cents;
  }

  public long deposit(String amount) {
    return deposit(Long.parseLong(amount));
  }

  public long deposit(Map.Entry<String, Long> entry, int... more) {
    return deposit(entry.getValue() + more.length);
  }

  abstract static class Rule {
    abstract boolean allows(long amount);

    static Rule upTo(List<String> names, long most) {
      return new Rule() {
        boolean allows(long amount) {
          return amount <= most;
        }
      };
    }
  }

  enum Kind {
    SAVINGS,
    CHECKING;

    String label() {
      return name().toLowerCase();
    }
  }
}
`,
}

func outlineClasses(t *testing.T) (account []byte, siblings Siblings) {
	t.Helper()
	dir := compileJava(t, outlineFixture)
	return readClass(t, dir, "p/Account"), SiblingsBeside(dir+"/p/Account.class", "p/Account")
}

// An outline is every declaration with the bodies left out - also those of
// the classes it declares.
func TestDecompileOutline(t *testing.T) {
	account, siblings := outlineClasses(t)
	got, err := DecompileOutline(account, siblings)
	if err != nil {
		t.Fatal(err)
	}
	want := `package p;

public class Account {
public static final int LIMIT = 100;
private long cents;

public Account(long arg0) {
/* left out */
}

public long deposit(long arg0) {
/* left out */
}

public long deposit(java.lang.String arg0) {
/* left out */
}

public long deposit(java.util.Map.Entry arg0, int... arg1) {
/* left out */
}

enum Kind {
SAVINGS, CHECKING;

private Kind() {
/* left out */
}

java.lang.String label() {
/* left out */
}
}

abstract static class Rule {

abstract boolean allows(long arg0);

static p.Account.Rule upTo(java.util.List arg0, long arg1) {
/* left out */
}
}
}
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if diagnostics := ParseSourceFile("Account.java", got).AsSourceFile().ParseDiagnostics; len(diagnostics) > 0 {
		t.Errorf("the outline does not parse: %s", diagnostics[0].MessageText)
	}
	// The whole source is unchanged by the outline having been asked for.
	whole, err := DecompileWith(account, siblings)
	if err != nil || !strings.Contains(whole, "this.cents = this.cents + arg0;") || strings.Contains(whole, outlineBody) {
		t.Errorf("the whole source: %v\n%s", err, whole)
	}
}

func TestDecompileMember(t *testing.T) {
	account, siblings := outlineClasses(t)
	for _, one := range []struct {
		member string
		want   []string // the heads of the methods written, in order
	}{
		{"deposit", []string{"public long deposit(long arg0) {", "public long deposit(java.lang.String arg0) {", "public long deposit(java.util.Map.Entry arg0, int... arg1) {"}},
		{"deposit(long)", []string{"public long deposit(long arg0) {"}},
		{"deposit(String)", []string{"public long deposit(java.lang.String arg0) {"}},
		{"deposit( java.lang.String )", []string{"public long deposit(java.lang.String arg0) {"}},
		{"deposit(Map.Entry<String, Long>, int...)", []string{"public long deposit(java.util.Map.Entry arg0, int... arg1) {"}},
		{"deposit(java.util.Map$Entry, int[])", []string{"public long deposit(java.util.Map.Entry arg0, int... arg1) {"}},
		{"deposit(J)J", []string{"public long deposit(long arg0) {"}},
		{"deposit(Ljava/lang/String;)J", []string{"public long deposit(java.lang.String arg0) {"}},
		{"<init>", []string{"public Account(long arg0) {"}},
		{"Account", []string{"public Account(long arg0) {"}},
		{"Account(long)", []string{"public Account(long arg0) {"}},
		{"<clinit>", []string{"static {"}},
	} {
		got, err := DecompileMember(account, siblings, one.member)
		if err != nil {
			t.Errorf("%s: %v", one.member, err)
			continue
		}
		if !strings.HasPrefix(got, "package p;\n\npublic class Account {\n") || !strings.HasSuffix(got, "}\n}\n") {
			t.Errorf("%s: not inside the declaration of its class:\n%s", one.member, got)
		}
		var heads []string
		for line := range strings.SplitSeq(got, "\n") {
			if strings.HasSuffix(line, ") {") && !strings.HasPrefix(line, "if ") || line == "static {" {
				heads = append(heads, line)
			}
		}
		if strings.Join(heads, "\n") != strings.Join(one.want, "\n") {
			t.Errorf("%s: methods = %q, want %q\n%s", one.member, heads, one.want, got)
		}
		if strings.Contains(got, "LIMIT") || strings.Contains(got, "enum Kind") {
			t.Errorf("%s: more than the member was written:\n%s", one.member, got)
		}
	}
	got, err := DecompileMember(account, siblings, "deposit(long)")
	if err != nil || !strings.Contains(got, "this.cents = this.cents + arg0;") {
		t.Errorf("the body is not the decompiled one: %v\n%s", err, got)
	}

	for member, want := range map[string]string{
		"missing":          "no method missing in p.Account",
		"deposit(int)":     "no deposit(int) in p.Account; it has deposit(long), deposit(java.lang.String), deposit(java.util.Map$Entry, int[])",
		"deposit(J)V":      "no deposit(J)V in p.Account; it has",
		"deposit()":        "no deposit() in p.Account; it has",
		"deposit(long":     "a parameter list that does not close",
		"(long)":           "no method name",
		"":                 "no method name",
		"deposit(g.Entry)": "no deposit(g.Entry) in p.Account",
	} {
		if _, err := DecompileMember(account, siblings, member); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", member, err, want)
		}
	}
}

// A member of an enum is written after the `;` its constants end with.
func TestDecompileMemberOfAnEnum(t *testing.T) {
	dir := compileJava(t, outlineFixture)
	got, err := DecompileMember(readClass(t, dir, "p/Account$Kind"), nil, "label")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "enum Account$Kind {\n;\n\njava.lang.String label() {") {
		t.Errorf("got:\n%s", got)
	}
	if diagnostics := ParseSourceFile("Kind.java", got).AsSourceFile().ParseDiagnostics; len(diagnostics) > 0 {
		t.Errorf("the member does not parse: %s", diagnostics[0].MessageText)
	}
}

func TestDisassembleMember(t *testing.T) {
	account, _ := outlineClasses(t)
	got, err := DisassembleMember(account, "deposit(String)")
	if err != nil {
		t.Fatal(err)
	}
	whole, err := Disassemble(account)
	if err != nil {
		t.Fatal(err)
	}
	// The member's block is the one of the whole listing, and the only one.
	head := "  public long deposit(java.lang.String);\n    Code:\n"
	at := strings.Index(whole, head)
	if at < 0 {
		t.Fatalf("the listing has no such method:\n%s", whole)
	}
	block := whole[at:]
	block = block[:strings.Index(block, "\n\n")+1]
	want := "Compiled from \"Account.java\"\npublic class p.Account {\n" + block + "}\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if _, err := DisassembleMember(account, "missing"); err == nil || !strings.Contains(err.Error(), "no method missing in p.Account") {
		t.Errorf("err = %v", err)
	}
}

// A constructor is found by the parameters source declares, a name alone
// leaves the bridge javac added out, and a head copied from the tool's own
// output - names, spaces, a throws clause - selects what it was copied from.
func TestSelectMethodsAsSourceDeclaresThem(t *testing.T) {
	dir := compileJava(t, map[string]string{"p/Shapes.java": `package p;

public class Shapes implements Comparable<Shapes> {
  public int compareTo(Shapes other) { return 0; }
  void run(String[] names, int... more) throws java.io.IOException {}
  Runnable lambda() { return () -> System.out.println(this); }

  class Inner {
    Inner(int size) {}
  }

  enum Color {
    RED("r");
    Color(String code) {}
  }
}
`})
	heads := func(class, member string) string {
		t.Helper()
		classFile, err := ReadClassFile(readClass(t, dir, class))
		if err != nil {
			t.Fatal(err)
		}
		methods, err := selectMethods(classFile, member)
		if err != nil {
			return err.Error()
		}
		var out []string
		for _, method := range methods {
			out = append(out, method.Name+method.Descriptor)
		}
		return strings.Join(out, " ")
	}
	for _, one := range []struct{ class, member, want string }{
		{"p/Shapes$Inner", "Inner(int)", "<init>(Lp/Shapes;I)V"},
		{"p/Shapes$Inner", "<init>(p.Shapes, int)", "<init>(Lp/Shapes;I)V"},
		{"p/Shapes$Color", "Color(String)", "<init>(Ljava/lang/String;ILjava/lang/String;)V"},
		{"p/Shapes$Color", "Color(int)", "no Color(int) in p.Shapes$Color; it has <init>(java.lang.String, int, java.lang.String)"},
		{"p/Shapes", "compareTo", "compareTo(Lp/Shapes;)I"},
		{"p/Shapes", "compareTo(Object)", "compareTo(Ljava/lang/Object;)I"},
		{"p/Shapes", "lambda$lambda$0", "lambda$lambda$0()V"},
		{"p/Shapes", "run(java.lang.String[] arg0, int... arg1) throws java.io.IOException", "run([Ljava/lang/String;[I)V"},
		{"p/Shapes", "run(String [] names, int ... more)", "run([Ljava/lang/String;[I)V"},
		{"p/Shapes", "run(String, int[])", "no run(String, int[]) in p.Shapes; it has run(java.lang.String[], int[])"},
	} {
		if got := heads(one.class, one.member); got != one.want {
			t.Errorf("%s#%s = %s, want %s", one.class, one.member, got, one.want)
		}
	}
}
