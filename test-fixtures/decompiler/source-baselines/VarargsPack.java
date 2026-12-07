import java.lang.Object;
import java.lang.String;

class VarargsPack {

  static int sum(int... arg0) {
    return arg0.length;
  }

  static String join(String arg0, Object... arg1) {
    return arg0;
  }

  int callPrim() {
    return sum(new int[] {1, 2, 3});
  }

  int callEmpty() {
    return sum(new int[0]);
  }

  String callMixed() {
    return join("-", new Object[] {"a", "b"});
  }
}
