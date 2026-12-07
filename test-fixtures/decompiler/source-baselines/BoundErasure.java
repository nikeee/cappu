import java.lang.CharSequence;
import java.lang.Comparable;
import java.lang.Object;

class BoundErasure<T extends CharSequence> {
  CharSequence v;

  CharSequence get() {
    return this.v;
  }

  int len() {
    return this.v.length();
  }

  static int cmp(Comparable arg0, Comparable arg1) {
    return arg0.compareTo(arg1);
  }

  static Object id(Object arg0) {
    return arg0;
  }
}
